package config

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// fileConfig is the optional YAML shape loaded from CONFIG_FILE.
// Field names match the bucket env comments (camelCase).
type fileConfig struct {
	ListenAddr         *string               `yaml:"listenAddr"`
	JWTSecret          *string               `yaml:"jwtSecret"`
	JWTIssuer          *string               `yaml:"jwtIssuer"`
	JWTAudience        *string               `yaml:"jwtAudience"`
	AllowNoJWT         yamlBool              `yaml:"allowNoJWT"`
	DefaultExpireSec   *int                  `yaml:"defaultExpireSec"`
	MaxExpireSec       *int                  `yaml:"maxExpireSec"`
	CORSAllowedOrigins yamlStringList        `yaml:"corsAllowedOrigins"`
	MaxBodyBytes       *int64                `yaml:"maxBodyBytes"`
	Bucket             map[string]fileBucket `yaml:"bucket"`
}

type fileBucket struct {
	Name                *string        `yaml:"name"`
	Endpoint            *string        `yaml:"endpoint"`
	PublicEndpoint      *string        `yaml:"publicEndpoint"`
	AccessKey           *string        `yaml:"accessKey"`
	SecretKey           *string        `yaml:"secretKey"`
	CDNDomain           *string        `yaml:"cdnDomain"`
	UseSSL              yamlBool       `yaml:"useSSL"`
	Region              *string        `yaml:"region"`
	Addressing          *string        `yaml:"addressing"`
	MaxUploadBytes      *int64         `yaml:"maxUploadBytes"`
	AllowedContentTypes yamlStringList `yaml:"allowedContentTypes"`
}

type yamlBool struct {
	Set bool
	Val bool
}

func (b *yamlBool) UnmarshalYAML(n *yaml.Node) error {
	if n == nil || n.Kind == 0 || (n.Kind == yaml.ScalarNode && strings.TrimSpace(n.Value) == "") {
		return nil
	}
	s := strings.TrimSpace(n.Value)
	v, err := strconv.ParseBool(s)
	if err != nil {
		return fmt.Errorf("invalid boolean %q", n.Value)
	}
	b.Set = true
	b.Val = v
	return nil
}

type yamlStringList struct {
	Set  bool
	Vals []string
}

func (l *yamlStringList) UnmarshalYAML(n *yaml.Node) error {
	if n == nil || n.Kind == 0 {
		return nil
	}
	l.Set = true
	switch n.Kind {
	case yaml.ScalarNode:
		l.Vals = splitList(n.Value)
		return nil
	case yaml.SequenceNode:
		out := make([]string, 0, len(n.Content))
		for _, c := range n.Content {
			if v := strings.TrimSpace(c.Value); v != "" {
				out = append(out, v)
			}
		}
		l.Vals = out
		return nil
	default:
		return fmt.Errorf("expected string or list")
	}
}

func loadYAMLFile(path string) (*fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("CONFIG_FILE %s: %w", path, err)
	}
	expanded := expandEnv(string(data))
	var fc fileConfig
	if err := yaml.Unmarshal([]byte(expanded), &fc); err != nil {
		return nil, fmt.Errorf("CONFIG_FILE %s: %w", path, err)
	}
	return &fc, nil
}

func applyFileConfig(cfg *Config, fc *fileConfig) error {
	if fc.ListenAddr != nil && strings.TrimSpace(*fc.ListenAddr) != "" {
		cfg.ListenAddr = strings.TrimSpace(*fc.ListenAddr)
	}
	if fc.JWTSecret != nil {
		cfg.JWTSecret = *fc.JWTSecret
	}
	if fc.JWTIssuer != nil {
		cfg.JWTIssuer = strings.TrimSpace(*fc.JWTIssuer)
	}
	if fc.JWTAudience != nil {
		cfg.JWTAudience = strings.TrimSpace(*fc.JWTAudience)
	}
	if fc.AllowNoJWT.Set {
		cfg.AllowNoJWT = fc.AllowNoJWT.Val
	}
	if fc.DefaultExpireSec != nil {
		cfg.DefaultExpire = seconds(*fc.DefaultExpireSec)
	}
	if fc.MaxExpireSec != nil {
		cfg.MaxExpire = seconds(*fc.MaxExpireSec)
	}
	if fc.CORSAllowedOrigins.Set {
		cfg.CORSAllowedOrigins = fc.CORSAllowedOrigins.Vals
	}
	if fc.MaxBodyBytes != nil {
		cfg.MaxBodyBytes = *fc.MaxBodyBytes
	}
	return nil
}

func bucketsFromYAML(fc *fileConfig) ([]BucketConfig, error) {
	if len(fc.Bucket) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(fc.Bucket))
	for k := range fc.Bucket {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]BucketConfig, 0, len(keys))
	for _, key := range keys {
		fb := fc.Bucket[key]
		envKey := bucketEnvKey(key)
		b := BucketConfig{Name: strings.ToLower(envKey)}
		if fb.Name != nil && strings.TrimSpace(*fb.Name) != "" {
			b.Name = strings.TrimSpace(*fb.Name)
		}
		if fb.Endpoint != nil {
			b.Endpoint = strings.TrimSpace(*fb.Endpoint)
		}
		if fb.PublicEndpoint != nil {
			b.PublicEndpoint = strings.TrimSpace(*fb.PublicEndpoint)
		}
		if fb.AccessKey != nil {
			b.AccessKey = strings.TrimSpace(*fb.AccessKey)
		}
		if fb.SecretKey != nil {
			b.SecretKey = strings.TrimSpace(*fb.SecretKey)
		}
		if fb.CDNDomain != nil {
			b.CDNDomain = strings.TrimSpace(*fb.CDNDomain)
		}
		if fb.UseSSL.Set {
			b.UseSSL = fb.UseSSL.Val
		}
		if fb.Region != nil {
			b.Region = strings.TrimSpace(*fb.Region)
		}
		if fb.Addressing != nil {
			b.Addressing = strings.TrimSpace(*fb.Addressing)
		}
		if fb.MaxUploadBytes != nil {
			b.MaxUploadBytes = *fb.MaxUploadBytes
		}
		if fb.AllowedContentTypes.Set {
			b.AllowedContentTypes = fb.AllowedContentTypes.Vals
		}
		if err := overlayBucketFromEnv(envKey, &b); err != nil {
			return nil, err
		}
		if err := validateBucket("BUCKET_"+envKey, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func bucketEnvKey(key string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
}

func overlayBucketFromEnv(key string, b *BucketConfig) error {
	prefix := "BUCKET_" + key
	if v := strings.TrimSpace(os.Getenv(prefix + "_NAME")); v != "" {
		b.Name = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_ENDPOINT")); v != "" {
		b.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_PUBLICENDPOINT")); v != "" {
		b.PublicEndpoint = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_ACCESSKEY")); v != "" {
		b.AccessKey = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_SECRETKEY")); v != "" {
		b.SecretKey = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_CDNDOMAIN")); v != "" {
		b.CDNDomain = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_REGION")); v != "" {
		b.Region = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_ADDRESSING")); v != "" {
		b.Addressing = v
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_ALLOWEDCONTENTTYPES")); v != "" {
		b.AllowedContentTypes = splitList(v)
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_USESSL")); v != "" {
		useSSL, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s_USESSL: invalid boolean %q", prefix, v)
		}
		b.UseSSL = useSSL
	}
	if v := strings.TrimSpace(os.Getenv(prefix + "_MAXUPLOADBYTES")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("%s_MAXUPLOADBYTES: invalid integer %q", prefix, v)
		}
		b.MaxUploadBytes = n
	}
	return nil
}
