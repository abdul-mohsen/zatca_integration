package zatca

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/models"
)

func TestPemToBase64(t *testing.T) {
	pem := `-----BEGIN CERTIFICATE REQUEST-----
MIIBkTCB+wIBADBTMQswCQYDVQQGEwJTQTENMAsGA1UECwwEVGVzdDEVMBMGA1UE
CgwMVGVzdCBPcmcgTFREMR4wHAYDVQQDDBVUU1QtMTIzNDU2Nzg5LTMwMDAwMDAw
QUFHZ0F3SUJBZ0lCQURBTkJna3Foa2lHOXcwQkFRc0ZBREE9TVFzd0NRWURWUVFE
-----END CERTIFICATE REQUEST-----`

	b64 := pemToBase64(pem)
	if b64 == "" {
		t.Fatal("empty result")
	}
	if len(b64) < 10 {
		t.Error("result too short")
	}
	// Should not contain PEM markers
	if contains(b64, "-----") {
		t.Error("should not contain PEM markers")
	}
	// Should not contain newlines
	if contains(b64, "\n") {
		t.Error("should not contain newlines")
	}
}

func TestNew(t *testing.T) {
	// Test creating service from config
	cfg := &config.Config{
		Env: config.Sandbox,
		OTP: "123456",
	}
	svc := New(cfg)
	if svc == nil {
		t.Fatal("service is nil")
	}
	if svc.Client == nil {
		t.Fatal("client is nil")
	}
	if svc.SDK == nil {
		t.Fatal("SDK is nil")
	}
}

func contains(s, sub string) bool {
	return len(s) > 0 && len(sub) > 0 && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func generateTestCertAndKey(t *testing.T) (privPEM string, doubleEncodedToken string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	privDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: privDER}))

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "test-zatca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	innerBase64 := base64.StdEncoding.EncodeToString(certDER)
	doubleEncodedToken = base64.StdEncoding.EncodeToString([]byte(innerBase64))
	return privPEM, doubleEncodedToken
}

func newTestOnboardService(serverURL, otp string) *Service {
	cfg := &config.Config{
		Env:              config.Sandbox,
		ProviderEndpoint: serverURL,
		OTP:              otp,
		Seller: config.SellerInfo{
			Name:       "Acme Trading LLC",
			NameAR:     "شركة أكمي",
			VAT:        "310175397400003",
			CRN:        "1010123456",
			Street:     "King Fahd Rd",
			Building:   "1234",
			District:   "Olaya",
			City:       "Riyadh",
			PostalCode: "12211",
			Country:    "SA",
		},
	}
	svc := New(cfg)
	svc.signComplianceInvoice = func(xmlContent string) (string, string, error) {
		return xmlContent, "ZmFrZS1oYXNo", nil
	}
	return svc
}

func TestOnboardWithCSRProgressContextHappyPath(t *testing.T) {
	privPEM, compToken := generateTestCertAndKey(t)
	_, prodToken := generateTestCertAndKey(t)

	var (
		complianceCalls int
		invoiceCalls    int
		prodCalls       int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compliance":
			complianceCalls++
			if got := r.Header.Get("OTP"); got != "654321" {
				t.Errorf("OTP header = %q; want 654321", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestID":           101,
				"binarySecurityToken": compToken,
				"secret":              "comp-secret",
			})
		case "/compliance/invoices":
			invoiceCalls++
			_ = json.NewEncoder(w).Encode(models.InvoiceResponse{
				Status:            "REPORTED",
				ValidationResults: &models.ValidationResults{Status: "PASS"},
			})
		case "/production/csids":
			prodCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestID":           202,
				"binarySecurityToken": prodToken,
				"secret":              "prod-secret",
			})
		default:
			t.Errorf("unexpected ZATCA path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTestOnboardService(server.URL, "654321")
	const csrPEM = "-----BEGIN CERTIFICATE REQUEST-----\nMIIB\n-----END CERTIFICATE REQUEST-----"

	var steps []string
	res, err := svc.OnboardWithCSRProgressContext(context.Background(), csrPEM, privPEM, func(step string) {
		steps = append(steps, step)
	})
	if err != nil {
		t.Fatalf("OnboardWithCSRProgressContext() error = %v", err)
	}
	wantSteps := []string{OnboardStepCompliance, OnboardStepInvoices}
	if !reflect.DeepEqual(steps, wantSteps) {
		t.Fatalf("progress steps = %v; want %v", steps, wantSteps)
	}
	if complianceCalls != 1 || invoiceCalls != 6 || prodCalls != 1 {
		t.Fatalf("API call counts compliance=%d invoices=%d prod=%d; want 1/6/1", complianceCalls, invoiceCalls, prodCalls)
	}
	if res.ComplianceCert != compToken || res.ComplianceSecret != "comp-secret" || res.ComplianceRequestID != "101" {
		t.Fatalf("unexpected compliance result: %+v", res)
	}
	if res.ProductionCert != prodToken || res.ProductionSecret != "prod-secret" || res.ProductionRequestID != "202" {
		t.Fatalf("unexpected production result: %+v", res)
	}
}

func TestOnboardWithCSRProgressContextWrongOTPStopsAtCompliance(t *testing.T) {
	privPEM, _ := generateTestCertAndKey(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"Invalid-OTP","message":"Invalid OTP"}`))
	}))
	defer server.Close()

	svc := newTestOnboardService(server.URL, "000000")
	const csrPEM = "-----BEGIN CERTIFICATE REQUEST-----\nMIIB\n-----END CERTIFICATE REQUEST-----"

	var steps []string
	_, err := svc.OnboardWithCSRProgressContext(context.Background(), csrPEM, privPEM, func(step string) {
		steps = append(steps, step)
	})
	if err == nil {
		t.Fatal("expected error for invalid OTP")
	}
	if !strings.Contains(err.Error(), "step 2 (compliance CSID)") {
		t.Fatalf("err = %v; want step 2 (compliance CSID)", err)
	}
	wantSteps := []string{OnboardStepCompliance}
	if !reflect.DeepEqual(steps, wantSteps) {
		t.Fatalf("progress steps = %v; want %v", steps, wantSteps)
	}
}

func TestOnboardWithCSRContextPreservesNilProgressCompatibility(t *testing.T) {
	privPEM, compToken := generateTestCertAndKey(t)
	_, prodToken := generateTestCertAndKey(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/compliance":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestID":           101,
				"binarySecurityToken": compToken,
				"secret":              "comp-secret",
			})
		case "/compliance/invoices":
			_ = json.NewEncoder(w).Encode(models.InvoiceResponse{
				Status:            "REPORTED",
				ValidationResults: &models.ValidationResults{Status: "PASS"},
			})
		case "/production/csids":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requestID":           202,
				"binarySecurityToken": prodToken,
				"secret":              "prod-secret",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	svc := newTestOnboardService(server.URL, "123456")
	res, err := svc.OnboardWithCSRContext(context.Background(), "-----BEGIN CERTIFICATE REQUEST-----\nMIIB\n-----END CERTIFICATE REQUEST-----", privPEM)
	if err != nil {
		t.Fatalf("OnboardWithCSRContext() error = %v", err)
	}
	if res.ProductionCert != prodToken {
		t.Fatalf("ProductionCert = %q; want %q", res.ProductionCert, prodToken)
	}
}
