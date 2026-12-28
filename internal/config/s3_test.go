package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadS3FromEnv(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	setUploadsBucket(t)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.S3Enabled() {
		t.Fatal("S3 API should be disabled without credentials")
	}

	t.Setenv("S3_ACCESS_KEY", "gateway")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for missing S3_SECRET_KEY")
	}
	t.Setenv("S3_SECRET_KEY", "gateway-secret")
	t.Setenv("S3_DOMAIN", "S3.Example.com")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.S3Enabled() || cfg.S3Credentials[0].SecretKey != "gateway-secret" {
		t.Fatalf("unexpected credentials: %+v", cfg.S3Credentials)
	}
	if cfg.S3Domain != "s3.example.com" {
		t.Fatalf("S3Domain = %q", cfg.S3Domain)
	}
}

func TestLoadS3FromYAML(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	setUploadsBucket(t)
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	body := `
s3:
  credentials:
    - accessKey: "${S3_ACCESS_KEY:-}"
      secretKey: "${S3_SECRET_KEY:-}"
    - accessKey: reader
      secretKey: reader-secret
      bucket: uploads
      allowedPrefixes: [demo/]
      scopes: [read]
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.S3Credentials) != 1 {
		t.Fatalf("credentials = %+v", cfg.S3Credentials)
	}
	c := cfg.S3Credentials[0]
	if c.Bucket != "uploads" || len(c.AllowedPrefixes) != 1 || c.Scopes[0] != "read" {
		t.Fatalf("credential = %+v", c)
	}
}
