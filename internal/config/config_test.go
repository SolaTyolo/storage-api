package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateConfigEnv(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	unsetIfPresent(t, "ENV_FILE")
	unsetIfPresent(t, "CONFIG_FILE")
	unsetIfPresent(t, "JWT_SECRET")
	unsetIfPresent(t, "ALLOW_NO_JWT")
	unsetIfPresent(t, "LISTEN_ADDR")
	unsetIfPresent(t, "JWT_ISSUER")
	unsetIfPresent(t, "JWT_AUDIENCE")
	unsetIfPresent(t, "DEFAULT_EXPIRE_SEC")
	unsetIfPresent(t, "MAX_EXPIRE_SEC")
	unsetIfPresent(t, "CORS_ALLOWED_ORIGINS")
	unsetIfPresent(t, "MAX_BODY_BYTES")
	unsetIfPresent(t, "S3_ACCESS_KEY")
	unsetIfPresent(t, "S3_SECRET_KEY")
	unsetIfPresent(t, "S3_DOMAIN")
	for _, e := range os.Environ() {
		key, _, ok := strings.Cut(e, "=")
		if ok && strings.HasPrefix(key, "BUCKET_") {
			unsetIfPresent(t, key)
		}
	}
}

func unsetIfPresent(t *testing.T, key string) {
	t.Helper()
	old, existed := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, old)
			return
		}
		_ = os.Unsetenv(key)
	})
}

func setUploadsBucket(t *testing.T) {
	t.Helper()
	t.Setenv("BUCKET_UPLOADS_ENDPOINT", "http://localhost:9000")
	t.Setenv("BUCKET_UPLOADS_ACCESSKEY", "a")
	t.Setenv("BUCKET_UPLOADS_SECRETKEY", "b")
	t.Setenv("BUCKET_UPLOADS_CDNDOMAIN", "http://cdn/uploads")
	t.Setenv("BUCKET_UPLOADS_USESSL", "false")
}

func TestLoad(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	setUploadsBucket(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Buckets) != 1 || cfg.Buckets[0].Key != "uploads" || cfg.Buckets[0].Name != "uploads" {
		t.Fatalf("unexpected buckets: %+v", cfg.Buckets)
	}
	if _, ok := cfg.GetBucket("uploads"); !ok {
		t.Fatal("GetBucket failed")
	}
	if cfg.AllowNoJWT {
		t.Fatal("AllowNoJWT must be false when JWT_SECRET is set")
	}
}

func TestLoadMultipleBuckets(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	setUploadsBucket(t)
	t.Setenv("BUCKET_AVATARS_NAME", "avatars")
	t.Setenv("BUCKET_AVATARS_ENDPOINT", "http://localhost:9001")
	t.Setenv("BUCKET_AVATARS_ACCESSKEY", "x")
	t.Setenv("BUCKET_AVATARS_SECRETKEY", "y")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Buckets) != 2 {
		t.Fatalf("want 2 buckets, got %+v", cfg.Buckets)
	}
	if _, ok := cfg.GetBucket("avatars"); !ok {
		t.Fatal("missing avatars")
	}
}

func TestLoadRequiresBuckets(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when no BUCKET_<NAME>_* vars are set")
	}
}

func TestLoadRequiresSecretUnlessExplicitDevMode(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "")
	setUploadsBucket(t)
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "JWT_SECRET") {
		t.Fatalf("expected JWT_SECRET error, got %v", err)
	}

	t.Setenv("ALLOW_NO_JWT", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowNoJWT {
		t.Fatal("expected AllowNoJWT")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	cases := map[string]map[string]string{
		"bad int":         {"DEFAULT_EXPIRE_SEC": "abc"},
		"default > max":   {"DEFAULT_EXPIRE_SEC": "7200", "MAX_EXPIRE_SEC": "3600"},
		"max over s3 cap": {"MAX_EXPIRE_SEC": "999999999"},
		"endpoint with path": {
			"BUCKET_UPLOADS_ENDPOINT": "http://a:9000/s3",
		},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			isolateConfigEnv(t)
			t.Setenv("JWT_SECRET", "secret")
			setUploadsBucket(t)
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := Load(); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestUseVirtualHost(t *testing.T) {
	cases := []struct {
		cfg  BucketConfig
		want bool
	}{
		{BucketConfig{Endpoint: "http://rustfs:9000"}, false},
		{BucketConfig{Endpoint: "https://cos.ap-shanghai.myqcloud.com"}, false},
		{BucketConfig{Endpoint: "https://cos.ap-shanghai.myqcloud.com", Addressing: "path"}, false},
		{BucketConfig{Endpoint: "https://cos.ap-shanghai.myqcloud.com", Addressing: "virtual"}, true},
		{BucketConfig{Endpoint: "http://rustfs:9000", Addressing: "virtual"}, true},
	}
	for _, tc := range cases {
		if got := tc.cfg.UseVirtualHost(); got != tc.want {
			t.Errorf("%+v UseVirtualHost=%v want %v", tc.cfg, got, tc.want)
		}
	}
}

func TestContentTypeAllowed(t *testing.T) {
	b := BucketConfig{AllowedContentTypes: []string{"image/*", "application/pdf"}}
	for ct, want := range map[string]bool{
		"image/png":                 true,
		"IMAGE/JPEG":                true,
		"application/pdf":           true,
		"application/pdf; charset=": true,
		"text/html":                 false,
		"imagex/png":                false,
	} {
		if got := b.ContentTypeAllowed(ct); got != want {
			t.Errorf("ContentTypeAllowed(%q) = %v, want %v", ct, got, want)
		}
	}
	if !(BucketConfig{}).ContentTypeAllowed("anything/else") {
		t.Fatal("empty allowlist must allow all")
	}
}

func TestParseBucketEnvKey(t *testing.T) {
	key, field, ok := parseBucketEnvKey("BUCKET_UPLOADS_ENDPOINT")
	if !ok || key != "UPLOADS" || field != "ENDPOINT" {
		t.Fatalf("got %q %q %v", key, field, ok)
	}
	key, field, ok = parseBucketEnvKey("BUCKET_MY_BUCKET_ACCESSKEY")
	if !ok || key != "MY_BUCKET" || field != "ACCESSKEY" {
		t.Fatalf("got %q %q %v", key, field, ok)
	}
	if _, _, ok := parseBucketEnvKey("BUCKET_CONFIG"); ok {
		t.Fatal("BUCKET_CONFIG must not parse as a bucket field")
	}
}

func TestLoadFromYAML(t *testing.T) {
	isolateConfigEnv(t)
	path := filepath.Join(t.TempDir(), "buckets.yaml")
	content := `
listenAddr: ":9090"
jwtSecret: yaml-secret
defaultExpireSec: 120
bucket:
  uploads:
    endpoint: http://localhost:9000
    accessKey: yaml-ak
    secretKey: yaml-sk
    cdnDomain: http://cdn/uploads
    useSSL: false
    region: us-east-1
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":9090" || cfg.JWTSecret != "yaml-secret" {
		t.Fatalf("yaml scalars: %+v", cfg)
	}
	if cfg.DefaultExpire.Seconds() != 120 {
		t.Fatalf("defaultExpire=%s", cfg.DefaultExpire)
	}
	b, ok := cfg.GetBucket("uploads")
	if !ok || b.AccessKey != "yaml-ak" || b.SecretKey != "yaml-sk" {
		t.Fatalf("bucket: %+v ok=%v", b, ok)
	}
	if b.Key != "uploads" || b.Name != "uploads" {
		t.Fatalf("default key/name: %+v", b)
	}
}

func TestYAMLRoutesByKeyNotStorageName(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	path := filepath.Join(t.TempDir(), "buckets.yaml")
	content := `
jwtSecret: ${JWT_SECRET}
bucket:
  develop:
    name: develop-1490074736
    endpoint: https://cos.ap-shanghai.myqcloud.com
    accessKey: ak
    secretKey: sk
    region: ap-shanghai
    addressing: virtual
    useSSL: true
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	b, ok := cfg.GetBucket("develop")
	if !ok {
		t.Fatal("missing public key develop")
	}
	if b.Key != "develop" || b.Name != "develop-1490074736" {
		t.Fatalf("bucket: %+v", b)
	}
	if _, ok := cfg.GetBucket("develop-1490074736"); ok {
		t.Fatal("storage name must not be a public lookup key")
	}
}

func TestYAMLEnvInterpolationAndOverride(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "env-secret")
	t.Setenv("BUCKET_UPLOADS_ACCESSKEY", "from-env")
	t.Setenv("BUCKET_UPLOADS_SECRETKEY", "from-env-sk")
	path := filepath.Join(t.TempDir(), "buckets.yaml")
	content := `
jwtSecret: ${JWT_SECRET}
bucket:
  uploads:
    endpoint: ${BUCKET_UPLOADS_ENDPOINT:-http://localhost:9000}
    accessKey: ${BUCKET_UPLOADS_ACCESSKEY}
    secretKey: yaml-sk
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != "env-secret" {
		t.Fatalf("JWTSecret=%q", cfg.JWTSecret)
	}
	b, ok := cfg.GetBucket("uploads")
	if !ok {
		t.Fatal("missing uploads")
	}
	if b.AccessKey != "from-env" || b.SecretKey != "from-env-sk" {
		t.Fatalf("env should override yaml secrets: %+v", b)
	}
	if b.Endpoint != "http://localhost:9000" {
		t.Fatalf("endpoint default: %q", b.Endpoint)
	}
}

func TestLoadDotEnvDoesNotOverrideProcessEnv(t *testing.T) {
	isolateConfigEnv(t)
	dir := t.TempDir()
	envPath := filepath.Join(dir, "app.env")
	body := "JWT_SECRET=from-file\nBUCKET_UPLOADS_ENDPOINT=http://localhost:9000\nBUCKET_UPLOADS_ACCESSKEY=file-ak\nBUCKET_UPLOADS_SECRETKEY=file-sk\n"
	if err := os.WriteFile(envPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENV_FILE", envPath)
	t.Setenv("JWT_SECRET", "from-process")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != "from-process" {
		t.Fatalf("JWTSecret=%q", cfg.JWTSecret)
	}
	b, ok := cfg.GetBucket("uploads")
	if !ok || b.AccessKey != "file-ak" {
		t.Fatalf("dotenv buckets: %+v ok=%v", b, ok)
	}
}

func TestLoadDotEnvFromCwd(t *testing.T) {
	isolateConfigEnv(t)
	body := "JWT_SECRET=cwd-secret\nBUCKET_UPLOADS_ENDPOINT=http://localhost:9000\nBUCKET_UPLOADS_ACCESSKEY=a\nBUCKET_UPLOADS_SECRETKEY=b\n"
	if err := os.WriteFile(".env", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != "cwd-secret" {
		t.Fatalf("JWTSecret=%q", cfg.JWTSecret)
	}
}

func TestConfigFileMissing(t *testing.T) {
	isolateConfigEnv(t)
	t.Setenv("JWT_SECRET", "secret")
	t.Setenv("CONFIG_FILE", filepath.Join(t.TempDir(), "missing.yaml"))
	if _, err := Load(); err == nil {
		t.Fatal("expected missing CONFIG_FILE error")
	}
}

func TestExpandEnv(t *testing.T) {
	t.Setenv("EXPAND_A", "alpha")
	unsetIfPresent(t, "EXPAND_MISSING")
	got := expandEnv("x=${EXPAND_A} y=${EXPAND_MISSING:-def} z=$EXPAND_A $$HOME")
	if got != "x=alpha y=def z=alpha $HOME" {
		t.Fatalf("got %q", got)
	}
}
