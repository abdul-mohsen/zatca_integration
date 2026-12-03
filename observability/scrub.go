package observability

import (
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const redactedValue = "[REDACTED]"

var (
	pemPrivateKeyRe     = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	authHeaderValRe     = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9\-._~+/]+=*`)
	urlUserInfoRe       = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+):([^\s/]+)@`)
	mysqlDSNPassRe      = regexp.MustCompile(`([^:\s/@"']+):([^\s"']+)@(tcp|unix)\(`)
	jsonSecretRe        = regexp.MustCompile(`(?i)("(?:(?:[a-z0-9_]+_)?otp|password|passwd|secret|private_key|privatekey|zatca_private_key|encrypt_key|zatca_enc_key|metrics_token|monitor_pass|nats_password|db_pass|admin_db_pass|smtp_pass|compliance_secret|production_secret|zatca_compliance_secret|zatca_production_password|authorization|api_key|apikey|access_token|refresh_token)"\s*:\s*)"[^"]*"`)
	jsonNumericSecretRe = regexp.MustCompile(`(?i)("(?:(?:[a-z0-9_]+_)?otp)"\s*:\s*)\d+`)
	kvSecretRe          = regexp.MustCompile(`(?i)(\b(?:(?:[a-z0-9_]+_)?otp|password|passwd|secret|private_key|privatekey|zatca_private_key|encrypt_key|zatca_enc_key|metrics_token|monitor_pass|nats_password|db_pass|admin_db_pass|smtp_pass|compliance_secret|production_secret|zatca_compliance_secret|zatca_production_password|authorization|api_key|apikey|access_token|refresh_token)\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
)

var secretEnvVars = []string{
	"ENCRYPT_KEY",
	"ZATCA_ENC_KEY",
	"METRICS_TOKEN",
	"MONITOR_PASS",
	"NATS_PASSWORD",
	"DB_PASS",
	"ADMIN_DB_PASS",
	"SMTP_PASS",
	"PASSWORD",
	"OTEL_EXPORTER_OTLP_HEADERS",
	"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
}

var sensitiveQueryParams = map[string]struct{}{
	"otp":           {},
	"password":      {},
	"passwd":        {},
	"pass":          {},
	"secret":        {},
	"token":         {},
	"metrics_token": {},
	"authorization": {},
	"auth":          {},
	"api_key":       {},
	"apikey":        {},
	"key":           {},
	"private_key":   {},
}

var safeMetaSuffixes = []string{
	"_len",
	"_length",
	"_count",
	"_present",
	"_configured",
	"_set",
	"_exists",
	"_enabled",
}

var sensitiveKeyExact = map[string]struct{}{
	"otp":                       {},
	"password":                  {},
	"passwd":                    {},
	"pass":                      {},
	"secret":                    {},
	"private_key":               {},
	"privatekey":                {},
	"encrypt_key":               {},
	"zatca_enc_key":             {},
	"metrics_token":             {},
	"monitor_pass":              {},
	"nats_password":             {},
	"db_pass":                   {},
	"admin_db_pass":             {},
	"smtp_pass":                 {},
	"authorization":             {},
	"cookie":                    {},
	"set-cookie":                {},
	"api_key":                   {},
	"apikey":                    {},
	"access_token":              {},
	"refresh_token":             {},
	"token":                     {},
	"credential":                {},
	"credentials":               {},
	"compliance_secret":         {},
	"production_secret":         {},
	"zatca_compliance_secret":   {},
	"zatca_production_password": {},
	"zatca_private_key":         {},
}

// IsSensitiveKey reports whether an attribute or header key represents secret
// material whose value must never be written to logs or spans.
func IsSensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "" {
		return false
	}
	for _, suffix := range safeMetaSuffixes {
		if strings.HasSuffix(k, suffix) {
			return false
		}
	}
	if _, ok := sensitiveKeyExact[k]; ok {
		return true
	}
	if strings.HasSuffix(k, "_otp") || strings.HasSuffix(k, ".otp") || strings.HasPrefix(k, "otp_") || strings.Contains(k, "_otp_") {
		return true
	}
	for _, needle := range []string{
		"password",
		"passwd",
		"secret",
		"private_key",
		"privatekey",
		"enc_key",
		"encrypt_key",
		"metrics_token",
		"authorization",
		"api_key",
		"apikey",
	} {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

// ScrubString redacts private keys, credentials, OTPs, DSN passwords, URL
// passwords, Authorization tokens, and configured secret env values from s.
func ScrubString(s string) string {
	if s == "" {
		return ""
	}
	out := pemPrivateKeyRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	out = authHeaderValRe.ReplaceAllString(out, "$1 "+redactedValue)
	out = urlUserInfoRe.ReplaceAllString(out, "$1:"+redactedValue+"@")
	out = mysqlDSNPassRe.ReplaceAllString(out, "$1:"+redactedValue+"@$3(")
	out = jsonSecretRe.ReplaceAllString(out, `${1}"`+redactedValue+`"`)
	out = jsonNumericSecretRe.ReplaceAllString(out, `${1}"`+redactedValue+`"`)
	out = kvSecretRe.ReplaceAllString(out, `${1}`+redactedValue)
	out = scrubConfiguredEnvSecrets(out)
	return out
}

func scrubConfiguredEnvSecrets(s string) string {
	out := s
	for _, name := range secretEnvVars {
		val := strings.TrimSpace(os.Getenv(name))
		if len(val) < 6 {
			continue
		}
		if strings.Contains(out, val) {
			out = strings.ReplaceAll(out, val, redactedValue)
		}
		if strings.HasSuffix(name, "_HEADERS") {
			for _, pair := range strings.Split(val, ",") {
				parts := strings.SplitN(pair, "=", 2)
				if len(parts) != 2 {
					continue
				}
				v := strings.TrimSpace(parts[1])
				if len(v) >= 6 && strings.Contains(out, v) {
					out = strings.ReplaceAll(out, v, redactedValue)
				}
			}
		}
	}
	return out
}

// ScrubError returns a copy of err with sensitive values redacted.
// If err is nil, it returns nil.
func ScrubError(err error) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	scrubbed := ScrubString(raw)
	if scrubbed == raw {
		return err
	}
	return errors.New(scrubbed)
}

// ScrubErrorString returns a redacted string form of err, or "" when err is nil.
func ScrubErrorString(err error) string {
	if err == nil {
		return ""
	}
	return ScrubString(err.Error())
}

// ScrubWithValues runs ScrubString and additionally redacts exact occurrences
// of any explicit secret values (such as an in-memory OTP or private key).
func ScrubWithValues(s string, secrets ...string) string {
	out := ScrubString(s)
	for _, secret := range secrets {
		trimmed := strings.TrimSpace(secret)
		if trimmed == "" {
			continue
		}
		if strings.Contains(out, trimmed) {
			out = strings.ReplaceAll(out, trimmed, redactedValue)
		}
	}
	return out
}

// ScrubErrorWithValues returns a redacted copy of err with both pattern-based
// redaction and exact redaction of explicit secret values.
func ScrubErrorWithValues(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	scrubbed := ScrubWithValues(raw, secrets...)
	if scrubbed == raw {
		return err
	}
	return errors.New(scrubbed)
}

// ScrubURL redacts embedded credentials and sensitive query parameters from rawURL.
func ScrubURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ScrubString(trimmed)
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), redactedValue)
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if _, sensitive := sensitiveQueryParams[strings.ToLower(k)]; sensitive || IsSensitiveKey(k) {
				q.Set(k, redactedValue)
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return ScrubString(u.String())
}
