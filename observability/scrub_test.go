package observability

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestScrubStringRedactsAllSecretClasses(t *testing.T) {
	t.Setenv("ZATCA_ENC_KEY", "super-secret-enc-key-value")
	t.Setenv("METRICS_TOKEN", "metrics-bearer-secret-999")
	t.Setenv("NATS_PASSWORD", "nats-secret-pass-777")

	pemKey := "-----BEGIN EC PRIVATE KEY-----\nMHQCAQEEIFakeSecretKeyMaterial1234567890\n-----END EC PRIVATE KEY-----"
	cases := []struct {
		name      string
		input     string
		forbidden string
	}{
		{
			name:      "PEM private key",
			input:     "signing failed with key: " + pemKey,
			forbidden: "IFakeSecretKeyMaterial1234567890",
		},
		{
			name:      "OTP kv",
			input:     "onboard failed otp=987654 status=400",
			forbidden: "987654",
		},
		{
			name:      "OTP JSON",
			input:     `{"branch_id":1,"otp":"654321"}`,
			forbidden: "654321",
		},
		{
			name:      "Bearer Authorization",
			input:     "Authorization: Bearer topSecretJwtToken12345",
			forbidden: "topSecretJwtToken12345",
		},
		{
			name:      "Basic Authorization",
			input:     "Authorization: Basic dXNlcjpwYXNzMTIzNDU=",
			forbidden: "dXNlcjpwYXNzMTIzNDU=",
		},
		{
			name:      "MySQL DSN password",
			input:     "dial failed for zatca_daemon:My$ecretDBPass@tcp(127.0.0.1:3306)/zatca_master",
			forbidden: "My$ecretDBPass",
		},
		{
			name:      "MySQL DSN password containing @",
			input:     "dial failed for zatca_daemon:p@ss!w@rd#99@tcp(127.0.0.1:3306)/zatca_master",
			forbidden: "p@ss!w@rd#99",
		},
		{
			name:      "NATS URL password",
			input:     "connect nats://daemon:natsUrlSecretPass@nats.internal:4222 failed",
			forbidden: "natsUrlSecretPass",
		},
		{
			name:      "URL userinfo password containing @",
			input:     "connect nats://daemon:p@ss@word!@nats.internal:4222 failed",
			forbidden: "p@ss@word!",
		},
		{
			name:      "Unquoted numeric JSON OTP",
			input:     `{"branch_id":7,"otp":654321,"zatca_otp":112233}`,
			forbidden: "654321",
		},
		{
			name:      "zatca_private_key in JSON",
			input:     `{"zatca_private_key":"raw-key-blob-xyz"}`,
			forbidden: "raw-key-blob-xyz",
		},
		{
			name:      "zatca_private_key in kv",
			input:     "db error zatca_private_key=raw-kv-key-blob-789 failed",
			forbidden: "raw-kv-key-blob-789",
		},
		{
			name:      "CSID compliance and production secrets",
			input:     `{"compliance_secret":"comp-sec-abc","production_secret":"prod-sec-xyz"}`,
			forbidden: "comp-sec-abc",
		},
		{
			name:      "ZATCA_ENC_KEY env value",
			input:     "bad key super-secret-enc-key-value in config",
			forbidden: "super-secret-enc-key-value",
		},
		{
			name:      "METRICS_TOKEN env value",
			input:     "rejected token metrics-bearer-secret-999",
			forbidden: "metrics-bearer-secret-999",
		},
		{
			name:      "NATS_PASSWORD env value",
			input:     "auth error using nats-secret-pass-777",
			forbidden: "nats-secret-pass-777",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ScrubString(tc.input)
			if strings.Contains(got, tc.forbidden) {
				t.Fatalf("ScrubString(%q) leaked %q -> %q", tc.input, tc.forbidden, got)
			}
			if !strings.Contains(got, "[REDACTED") {
				t.Fatalf("ScrubString(%q) did not include redaction marker -> %q", tc.input, got)
			}
		})
	}
}

func TestScrubURLRedactsCredentialsAndQueryTokens(t *testing.T) {
	got := ScrubURL("https://user:urlpass123@collector.internal:4318/v1/traces?token=secretTok&foo=bar")
	if strings.Contains(got, "urlpass123") || strings.Contains(got, "secretTok") {
		t.Fatalf("ScrubURL leaked secrets: %q", got)
	}
	if !strings.Contains(got, "foo=bar") {
		t.Fatalf("ScrubURL dropped non-sensitive query param: %q", got)
	}
}

func TestLoggerRedactsSensitiveKeysAndErrors(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, "zatca-daemon", slog.LevelDebug)

	logger.ErrorContext(context.Background(),
		"request failed otp=112233",
		"otp", "112233",
		"zatca_otp", "445566",
		"onboard_otp", "778899",
		"private_key", "secret-key-body",
		"zatca_enc_key", "enc-key-abc",
		"authorization", "Bearer super-secret-bearer",
		"metrics_token", "metrics-tok-xyz",
		"tenant_key", "acme-0001",
		"cert_len", 512,
		"error", errors.New("mysql zatca_daemon:dbSecret99@tcp(127.0.0.1:3306)/tenant_acme failed"),
	)

	out := buf.String()
	for _, secret := range []string{
		"112233",
		"445566",
		"778899",
		"secret-key-body",
		"enc-key-abc",
		"super-secret-bearer",
		"metrics-tok-xyz",
		"dbSecret99",
	} {
		if strings.Contains(out, secret) {
			t.Errorf("JSON log leaked secret %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, `"tenant_key":"acme-0001"`) {
		t.Errorf("JSON log over-redacted benign tenant_key:\n%s", out)
	}
	if !strings.Contains(out, `"cert_len":512`) {
		t.Errorf("JSON log over-redacted benign cert_len:\n%s", out)
	}
}

func TestIsSensitiveKeyMatchesOTPVariantsWithoutFalsePositives(t *testing.T) {
	for _, k := range []string{"otp", "zatca_otp", "onboard_otp", "req.otp", "otp_code", "zatca_private_key"} {
		if !IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = false; want true", k)
		}
	}
	for _, k := range []string{"desktop", "isotope", "tenant_key", "cert_len"} {
		if IsSensitiveKey(k) {
			t.Errorf("IsSensitiveKey(%q) = true; want false", k)
		}
	}
}
