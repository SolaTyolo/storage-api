package config

import (
	"fmt"
	"os"
	"strings"
)

// S3Credential is an access key pair clients use to sign requests to the
// gateway's S3-compatible API. It is independent of upstream storage keys.
type S3Credential struct {
	AccessKey string
	SecretKey string
	// Bucket restricts the credential to one public bucket; empty allows all.
	Bucket string
	// AllowedPrefixes limits object keys (same semantics as the JWT claim).
	AllowedPrefixes []string
	// Scopes limits operations to "read" and/or "write"; empty allows both.
	Scopes []string
}

type fileS3 struct {
	Domain      string             `yaml:"domain"`
	Credentials []fileS3Credential `yaml:"credentials"`
}

type fileS3Credential struct {
	AccessKey       string         `yaml:"accessKey"`
	SecretKey       string         `yaml:"secretKey"`
	Bucket          string         `yaml:"bucket"`
	AllowedPrefixes yamlStringList `yaml:"allowedPrefixes"`
	Scopes          yamlStringList `yaml:"scopes"`
}

func loadS3(cfg *Config, fc *fileConfig) error {
	if fc != nil {
		cfg.S3Domain = fc.S3.Domain
		for _, c := range fc.S3.Credentials {
			cred := S3Credential{
				AccessKey:       strings.TrimSpace(c.AccessKey),
				SecretKey:       strings.TrimSpace(c.SecretKey),
				Bucket:          strings.TrimSpace(c.Bucket),
				AllowedPrefixes: c.AllowedPrefixes.Vals,
				Scopes:          c.Scopes.Vals,
			}
			// Placeholders such as ${S3_ACCESS_KEY:-} expand to empty when unset.
			if cred.AccessKey == "" && cred.SecretKey == "" {
				continue
			}
			cfg.S3Credentials = append(cfg.S3Credentials, cred)
		}
	}
	if v := strings.TrimSpace(os.Getenv("S3_DOMAIN")); v != "" {
		cfg.S3Domain = v
	}
	cfg.S3Domain = strings.Trim(strings.ToLower(strings.TrimSpace(cfg.S3Domain)), ".")
	if strings.ContainsAny(cfg.S3Domain, ":/") {
		return fmt.Errorf("S3_DOMAIN must be a bare hostname (got %q)", cfg.S3Domain)
	}

	ak := strings.TrimSpace(os.Getenv("S3_ACCESS_KEY"))
	sk := strings.TrimSpace(os.Getenv("S3_SECRET_KEY"))
	if ak != "" || sk != "" {
		replaced := false
		for i := range cfg.S3Credentials {
			if cfg.S3Credentials[i].AccessKey == ak {
				cfg.S3Credentials[i].SecretKey = sk
				replaced = true
			}
		}
		if !replaced {
			cfg.S3Credentials = append(cfg.S3Credentials, S3Credential{AccessKey: ak, SecretKey: sk})
		}
	}

	seen := map[string]bool{}
	for _, c := range cfg.S3Credentials {
		if c.AccessKey == "" || c.SecretKey == "" {
			return fmt.Errorf("S3 credentials require both access key and secret key")
		}
		if strings.ContainsAny(c.AccessKey, "/,= ") {
			return fmt.Errorf("S3 access key %q contains invalid characters", c.AccessKey)
		}
		if seen[c.AccessKey] {
			return fmt.Errorf("S3 access key %q is configured more than once", c.AccessKey)
		}
		seen[c.AccessKey] = true
		for _, s := range c.Scopes {
			if s != "read" && s != "write" {
				return fmt.Errorf("S3 credential %q: scope must be read or write (got %q)", c.AccessKey, s)
			}
		}
	}
	return nil
}

// S3Enabled reports whether the S3-compatible API is served.
func (c *Config) S3Enabled() bool {
	return len(c.S3Credentials) > 0
}
