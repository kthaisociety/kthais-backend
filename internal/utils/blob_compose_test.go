package utils

import (
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/joho/godotenv"
	"go.yaml.in/yaml/v3"
)

type composeFile struct {
	Services map[string]struct {
		Image       string            `yaml:"image"`
		Environment map[string]string `yaml:"environment"`
		Ports       []string          `yaml:"ports"`
		Volumes     []string          `yaml:"volumes"`
	} `yaml:"services"`
	Volumes map[string]any `yaml:"volumes"`
}

// The S3_* values in .env.example must reach the s3 service in
// docker-compose.yml: same bucket, same port, persisted volume. Copying
// .env.example to .env should give a working local blob store.
func TestComposeS3MatchesEnvExample(t *testing.T) {
	raw, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var compose composeFile
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}
	env, err := godotenv.Read("../../.env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}

	svc, ok := compose.Services["s3"]
	if !ok {
		t.Fatal("docker-compose.yml has no s3 service")
	}
	if !strings.HasPrefix(svc.Image, "adobe/s3mock:") {
		t.Errorf("s3 image = %q, want adobe/s3mock", svc.Image)
	}

	bucket := env["S3_BUCKET_FILES"]
	if bucket == "" {
		t.Fatal(".env.example has no S3_BUCKET_FILES")
	}
	initial := strings.Split(svc.Environment["COM_ADOBE_TESTING_S3MOCK_STORE_INITIAL_BUCKETS"], ",")
	if !slices.Contains(initial, bucket) {
		t.Errorf("s3 initial buckets = %v, want to include S3_BUCKET_FILES %q", initial, bucket)
	}

	endpoint, err := url.Parse(env["S3_ENDPOINT"])
	if err != nil || endpoint.Port() == "" {
		t.Fatalf("S3_ENDPOINT %q has no port", env["S3_ENDPOINT"])
	}
	wantPort := "127.0.0.1:" + endpoint.Port() + ":9090"
	if !slices.Contains(svc.Ports, wantPort) {
		t.Errorf("s3 ports = %v, want %q (from S3_ENDPOINT)", svc.Ports, wantPort)
	}

	root := svc.Environment["COM_ADOBE_TESTING_S3MOCK_STORE_ROOT"]
	if root == "" {
		t.Fatal("s3 service sets no COM_ADOBE_TESTING_S3MOCK_STORE_ROOT")
	}
	mounted := false
	for _, v := range svc.Volumes {
		name, path, _ := strings.Cut(v, ":")
		if path == root {
			mounted = true
			if _, declared := compose.Volumes[name]; !declared {
				t.Errorf("s3 volume %q is not declared under top-level volumes", name)
			}
		}
	}
	if !mounted {
		t.Errorf("s3 store root %q is not on a volume, so uploads are lost", root)
	}
}
