package zatca

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/zatca-go/zatca/client"
	"github.com/zatca-go/zatca/config"
	zcrypto "github.com/zatca-go/zatca/crypto"
	"github.com/zatca-go/zatca/invoice"
	"github.com/zatca-go/zatca/models"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/sdk"
)

// Service orchestrates ZATCA e-invoicing operations.
type Service struct {
	Config *config.Config
	Client *client.Client
	SDK    *sdk.SDK

	// signComplianceInvoice overrides SDK.SignInvoice in unit tests.
	signComplianceInvoice func(xmlContent string) (signedXML, hash string, err error)
}

// Onboarding step names passed to the progress callback of
// OnboardWithCSRProgressContext.
const (
	OnboardStepCompliance = "compliance"
	OnboardStepInvoices   = "invoices"
)

// New creates a new ZATCA service from configuration.
func New(cfg *config.Config) *Service {
	return &Service{
		Config: cfg,
		Client: client.New(cfg),
		SDK:    sdk.New(cfg),
	}
}

// --- Credentials ---

// Credentials holds ZATCA API credentials obtained during onboarding.
type Credentials struct {
	Certificate string // Base64-encoded X.509 certificate (BinarySecurityToken)
	Secret      string // API secret/password
	RequestID   string // Request ID from ZATCA
	PrivateKey  string // PEM-encoded private key (from CSR generation)
}

// --- Flow A: Onboarding ---

// OnboardResult holds the result of the complete onboarding flow.
type OnboardResult struct {
	CSR                 string
	PrivateKey          string
	ComplianceCert      string
	ComplianceSecret    string
	ComplianceRequestID string
	ProductionCert      string
	ProductionSecret    string
	ProductionRequestID string
}

// Onboard performs the complete ZATCA onboarding flow:
// 1. Generate CSR via SDK Docker
// 2. Request Compliance CSID from ZATCA
// 3. Submit 6 compliance invoices (standard + simplified × invoice/credit/debit)
// 4. Request Production CSID from ZATCA
func (s *Service) Onboard() (*OnboardResult, error) {
	return s.OnboardContext(context.Background())
}

// OnboardContext performs the complete ZATCA onboarding flow using ctx for
// tracing and structured log correlation.
func (s *Service) OnboardContext(ctx context.Context) (*OnboardResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	slog.InfoContext(ctx, "starting ZATCA onboard flow",
		"step", "onboard",
		"status", "started",
		"env", string(s.Config.Env),
		"base_url", observability.ScrubURL(s.Config.BaseURL()),
	)

	// Step 1: Generate CSR
	csrCtx, csrSpan := observability.Tracer().Start(ctx, "zatca.onboard.csr_generate")
	slog.InfoContext(csrCtx, "generating CSR",
		"step", "csr_generate",
		"status", "started",
		"common_name", s.Config.CSR.CommonName,
		"org_unit", s.Config.CSR.OrgUnit,
	)
	csrResult, err := s.SDK.GenerateCSR(s.Config.CSR)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		csrSpan.RecordError(scrubbed)
		csrSpan.SetStatus(codes.Error, scrubbed.Error())
		csrSpan.End()
		return nil, fmt.Errorf("step 1 (CSR): %w", err)
	}
	csrSpan.SetStatus(codes.Ok, "")
	csrSpan.End()
	slog.InfoContext(ctx, "CSR generated",
		"step", "csr_generate",
		"status", "ok",
		"csr_len", len(csrResult.CSR),
	)

	res, err := s.OnboardWithCSRContext(ctx, csrResult.CSR, csrResult.PrivateKey)
	if err != nil {
		return nil, err
	}
	res.CSR = csrResult.CSR
	res.PrivateKey = csrResult.PrivateKey
	return res, nil
}

// OnboardWithCSR runs steps 2–4 of onboarding using a CSR and private key
// that have already been generated (typically loaded from the database
// after a previous failed attempt). Steps:
//
//  2. Request Compliance CSID from ZATCA
//  3. Submit 6 compliance invoices
//  4. Request Production CSID from ZATCA
//
// The CSR + private key are NOT included in the returned OnboardResult
// so the caller is expected to know them already.
func (s *Service) OnboardWithCSR(csrPEM, privateKeyPEM string) (*OnboardResult, error) {
	return s.OnboardWithCSRContext(context.Background(), csrPEM, privateKeyPEM)
}

// OnboardWithCSRContext runs steps 2-4 of onboarding using ctx for child spans
// and outbound ZATCA HTTP trace propagation.
func (s *Service) OnboardWithCSRContext(ctx context.Context, csrPEM, privateKeyPEM string) (*OnboardResult, error) {
	return s.OnboardWithCSRProgressContext(ctx, csrPEM, privateKeyPEM, nil)
}

// OnboardWithCSRProgressContext runs steps 2-4 of onboarding using ctx for
// child spans and outbound ZATCA HTTP trace propagation. If onStep is non-nil,
// it is called with OnboardStepCompliance before requesting the Compliance CSID
// and with OnboardStepInvoices after Compliance CSID succeeds (before submitting
// compliance invoices and requesting Production CSID).
func (s *Service) OnboardWithCSRProgressContext(ctx context.Context, csrPEM, privateKeyPEM string, onStep func(step string)) (*OnboardResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := &OnboardResult{}

	// Inject the private key into the SDK so subsequent Docker commands can sign.
	if s.SDK != nil {
		s.SDK.SetCredentials(privateKeyPEM, "")
	}

	// Step 2: Request Compliance CSID
	if onStep != nil {
		onStep(OnboardStepCompliance)
	}
	compCtx, compSpan := observability.Tracer().Start(ctx, "zatca.onboard.compliance_csid")
	csrBase64 := pemToBase64(csrPEM)
	slog.InfoContext(compCtx, "requesting compliance CSID",
		"step", "compliance_csid",
		"status", "started",
		"env", string(s.Config.Env),
	)
	compResp, err := s.Client.ComplianceCSIDContext(compCtx, csrBase64)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, s.Config.OTP, privateKeyPEM)
		compSpan.RecordError(scrubbed)
		compSpan.SetStatus(codes.Error, scrubbed.Error())
		compSpan.End()
		return nil, fmt.Errorf("step 2 (compliance CSID): %w", err)
	}
	compSpan.SetAttributes(attribute.String("zatca.compliance_request_id", compResp.RequestID.String()))
	compSpan.SetStatus(codes.Ok, "")
	compSpan.End()
	slog.InfoContext(ctx, "compliance CSID received",
		"step", "compliance_csid",
		"status", "ok",
		"request_id_zatca", compResp.RequestID.String(),
		"cert_len", len(compResp.BinarySecurityToken),
	)
	result.ComplianceCert = compResp.BinarySecurityToken
	result.ComplianceSecret = compResp.Secret
	result.ComplianceRequestID = compResp.RequestID.String()

	// Update client credentials for compliance checks
	s.Config.ComplianceUsername = compResp.BinarySecurityToken
	s.Config.CompliancePassword = compResp.Secret

	// Update SDK with the compliance certificate for signing.
	//
	// ZATCA's /compliance and /production/csids endpoints return
	// `binarySecurityToken` as Base64(<cert.pem body>), where the inner body is
	// itself the raw Base64(DER) X.509 certificate (the same shape as the SDK's
	// shipped Data/Certificates/cert.pem). I.e. the token on the wire is
	// double-encoded. The Java SDK's InvoiceSigningService reads cert.pem and
	// calls Base64.getDecoder().decode(...) once, then
	// CertificateFactory.generateCertificate(...) on the result — so cert.pem
	// must contain Base64(DER), NOT Base64(Base64(DER)).
	//
	// Reproduced in Docker (zatca-test image, fatoora -sign):
	//   - writing the raw token (still doubly-encoded) → fails with
	//     "[ERROR] InvoiceSigningService - failed to sign invoice
	//      [please provide a valid certificate]"
	//   - writing base64-decoded(token) → signs successfully.
	//
	// Reference: ZATCA Discourse, "Decoding Binary Security Token":
	//   "Before signing any B2C invoice ensure to decode the BinarySecurityToken
	//    using Base64 and put the decoded BinarySecurityToken to the cert.pem".
	decodedCert, err := base64.StdEncoding.DecodeString(compResp.BinarySecurityToken)
	if err != nil {
		return nil, fmt.Errorf("step 2: base64-decode binarySecurityToken (len=%d): %w", len(compResp.BinarySecurityToken), err)
	}
	certPEM := string(decodedCert)
	slog.DebugContext(ctx, "decoded compliance certificate",
		"step", "compliance_csid",
		"encoded_cert_len", len(compResp.BinarySecurityToken),
		"cert_len", len(certPEM),
	)
	if s.SDK != nil {
		s.SDK.SetCredentials(privateKeyPEM, certPEM)
	}

	// Step 3: Submit 6 compliance invoices
	if onStep != nil {
		onStep(OnboardStepInvoices)
	}
	invCtx, invSpan := observability.Tracer().Start(ctx, "zatca.onboard.compliance_invoices")
	slog.InfoContext(invCtx, "submitting compliance invoices",
		"step", "compliance_invoices",
		"status", "started",
		"count", 6,
	)
	if err := s.submitComplianceInvoicesContext(invCtx, privateKeyPEM, compResp.BinarySecurityToken); err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, s.Config.OTP, privateKeyPEM, compResp.Secret)
		invSpan.RecordError(scrubbed)
		invSpan.SetStatus(codes.Error, scrubbed.Error())
		invSpan.End()
		return nil, fmt.Errorf("step 3 (compliance invoices): %w", err)
	}
	invSpan.SetStatus(codes.Ok, "")
	invSpan.End()
	slog.InfoContext(ctx, "all compliance invoices passed",
		"step", "compliance_invoices",
		"status", "ok",
		"count", 6,
	)

	// Step 4: Request Production CSID
	prodCtx, prodSpan := observability.Tracer().Start(ctx, "zatca.onboard.production_csid")
	slog.InfoContext(prodCtx, "requesting production CSID",
		"step", "production_csid",
		"status", "started",
		"request_id_zatca", compResp.RequestID.String(),
	)
	prodResp, err := s.Client.ProductionCSIDContext(prodCtx, compResp.RequestID.String())
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, s.Config.OTP, privateKeyPEM, compResp.Secret)
		prodSpan.RecordError(scrubbed)
		prodSpan.SetStatus(codes.Error, scrubbed.Error())
		prodSpan.End()
		return nil, fmt.Errorf("step 4 (production CSID): %w", err)
	}
	prodSpan.SetAttributes(attribute.String("zatca.production_request_id", prodResp.RequestID.String()))
	prodSpan.SetStatus(codes.Ok, "")
	prodSpan.End()
	slog.InfoContext(ctx, "production CSID received",
		"step", "production_csid",
		"status", "ok",
		"cert_len", len(prodResp.BinarySecurityToken),
	)
	result.ProductionCert = prodResp.BinarySecurityToken
	result.ProductionSecret = prodResp.Secret
	result.ProductionRequestID = prodResp.RequestID.String()

	// Update client credentials
	s.Config.ProductionUsername = prodResp.BinarySecurityToken
	s.Config.ProductionPassword = prodResp.Secret

	return result, nil
}

// submitComplianceInvoicesContext submits the 6 required compliance invoices.
func (s *Service) submitComplianceInvoicesContext(ctx context.Context, privateKeyPEM, certBase64 string) error {
	// Parse credentials for signing
	privKey, err := zcrypto.ParsePrivateKey([]byte(privateKeyPEM))
	if err != nil {
		return fmt.Errorf("parse private key: %w", err)
	}
	cert, err := zcrypto.ParseCertificate(certBase64)
	if err != nil {
		return fmt.Errorf("parse certificate: %w", err)
	}

	// Generate 6 test invoices: [standard, simplified] × [invoice, credit, debit]
	types := []struct {
		typeCode invoice.TypeCode
		subType  invoice.SubType
		name     string
	}{
		{invoice.TypeInvoice, invoice.SubTypeStandard, "Standard Invoice"},
		{invoice.TypeInvoice, invoice.SubTypeSimplified, "Simplified Invoice"},
		{invoice.TypeCreditNote, invoice.SubTypeStandard, "Standard Credit Note"},
		{invoice.TypeCreditNote, invoice.SubTypeSimplified, "Simplified Credit Note"},
		{invoice.TypeDebitNote, invoice.SubTypeStandard, "Standard Debit Note"},
		{invoice.TypeDebitNote, invoice.SubTypeSimplified, "Simplified Debit Note"},
	}

	pih := "NWZlY2ViNjZmZmM4NmYzOGQ5NTI3ODZjNmQ2OTZjNzljMmRiYzIzOWRkNGU5MWI0NjcyOWQ3M2EyN2ZiNTdlOQ=="
	icv := 1

	for i, t := range types {
		slog.DebugContext(ctx, "submitting compliance invoice",
			"step", "compliance_invoice",
			"index", i+1,
			"invoice_type", t.name,
		)
		inv := s.buildComplianceInvoice(t.typeCode, t.subType, icv, pih)

		signResult, err := s.signAndSubmitComplianceContext(ctx, inv, privKey, cert)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		slog.DebugContext(ctx, "compliance invoice passed",
			"step", "compliance_invoice",
			"status", "ok",
			"index", i+1,
			"invoice_type", t.name,
		)
		pih = signResult.InvoiceHash
		icv++
	}

	return nil
}

// buildComplianceInvoice creates a test invoice for compliance checking.
func (s *Service) buildComplianceInvoice(typeCode invoice.TypeCode, subType invoice.SubType, icv int, pih string) *invoice.Invoice {
	now := time.Now().UTC()
	inv := &invoice.Invoice{
		ID:        fmt.Sprintf("COMP-%06d", icv),
		UUID:      fmt.Sprintf("00000000-0000-0000-0000-%012d", icv),
		IssueDate: now,
		IssueTime: now,
		TypeCode:  typeCode,
		SubType:   subType,
		Supplier: invoice.Party{
			RegistrationName: s.Config.Seller.Name,
			VAT:              s.Config.Seller.VAT,
			SchemeID:         "CRN",
			ID:               s.Config.Seller.CRN,
			Street:           s.Config.Seller.Street,
			Building:         s.Config.Seller.Building,
			District:         s.Config.Seller.District,
			City:             s.Config.Seller.City,
			PostalCode:       s.Config.Seller.PostalCode,
			Country:          s.Config.Seller.Country,
		},
		PaymentMeans:        invoice.PaymentCash,
		PreviousInvoiceHash: pih,
		InvoiceCounterValue: icv,
		Lines: []invoice.LineItem{
			{
				Name:        "Compliance Test Item",
				Quantity:    1,
				UnitCode:    "PCE",
				UnitPrice:   100.00,
				TaxCategory: invoice.TaxStandard,
				TaxPercent:  15.00,
			},
		},
	}

	// AccountingCustomerParty is required by the UBL 2.1 Invoice schema
	// for BOTH standard and simplified invoices. The ZATCA SDK's shipped
	// Samples/Simplified/Invoice/Simplified_Invoice.xml includes a full
	// ACP with VAT, address and legal entity, so we use the same
	// `Fatoora Samples LTD` test customer for every compliance invoice.
	inv.Customer = invoice.Party{
		RegistrationName: "Fatoora Samples LTD",
		VAT:              "399999999800003",
		Street:           "Prince Sultan",
		Building:         "2322",
		District:         "Al-Murabba",
		City:             "Riyadh",
		PostalCode:       "23333",
		Country:          "SA",
	}

	// Credit/debit notes need a billing reference and KSA-10 reason note.
	if typeCode == invoice.TypeCreditNote || typeCode == invoice.TypeDebitNote {
		inv.BillingReferenceID = "COMP-000001"
		inv.InstructionNote = "Compliance test correction"
		// cbc:Note is also required on credit/debit notes per KSA-10.
		inv.Note = "Compliance test correction"
		inv.NoteLang = "en"
	}

	return inv
}

// signAndSubmitComplianceContext signs an invoice and submits it for compliance check.
func (s *Service) signAndSubmitComplianceContext(ctx context.Context, inv *invoice.Invoice, privKey interface{}, cert *zcrypto.CertInfo) (*zcrypto.SignResult, error) {
	// Generate XML
	xmlStr, err := inv.ToXML()
	if err != nil {
		return nil, fmt.Errorf("generate XML: %w", err)
	}
	slog.DebugContext(ctx, "signing compliance invoice via SDK",
		"step", "compliance_invoice",
		"xml_len", len(xmlStr),
	)

	// Sign using SDK Docker (most reliable for compliance)
	signFn := s.SDK.SignInvoice
	if s.signComplianceInvoice != nil {
		signFn = s.signComplianceInvoice
	}
	signedXML, hash, err := signFn(xmlStr)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}
	slog.DebugContext(ctx, "signed compliance invoice",
		"step", "compliance_invoice",
		"signed_xml_len", len(signedXML),
	)

	// Submit for compliance check
	invoiceB64 := base64.StdEncoding.EncodeToString([]byte(signedXML))
	req := models.InvoiceRequest{
		InvoiceHash: hash,
		UUID:        inv.UUID,
		Invoice:     invoiceB64,
	}

	resp, err := s.Client.ComplianceCheckContext(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("compliance check: %w", err)
	}

	if resp.ValidationResults != nil && len(resp.ValidationResults.ErrorMessages) > 0 {
		return nil, fmt.Errorf("compliance validation errors: %v", resp.ValidationResults.ErrorMessages)
	}

	return &zcrypto.SignResult{
		SignedXML:   signedXML,
		InvoiceHash: hash,
	}, nil
}

// --- Flow B: Report Simplified Invoice (B2C) ---

// ReportResult holds the result of reporting an invoice.
type ReportResult struct {
	SignedXML   string
	InvoiceHash string
	QRCode      string
	Status      string
	Warnings    []models.ErrorDetail
}

// ReportInvoice builds, signs, and reports a simplified invoice (B2C).
// Uses SDK Docker for signing.
func (s *Service) ReportInvoice(inv *invoice.Invoice) (*ReportResult, error) {
	if !inv.IsSimplified() {
		return nil, fmt.Errorf("ReportInvoice is for simplified (B2C) invoices only")
	}

	// Generate XML
	xmlStr, err := inv.ToXML()
	if err != nil {
		return nil, fmt.Errorf("generate XML: %w", err)
	}

	// Sign via SDK
	signedXML, hash, err := s.SDK.SignInvoice(xmlStr)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}

	// Submit to reporting API
	invoiceB64 := base64.StdEncoding.EncodeToString([]byte(signedXML))
	req := models.InvoiceRequest{
		InvoiceHash: hash,
		UUID:        inv.UUID,
		Invoice:     invoiceB64,
	}
	resp, err := s.Client.ReportInvoice(req)
	if err != nil {
		return nil, fmt.Errorf("report invoice: %w", err)
	}

	return &ReportResult{
		SignedXML:   signedXML,
		InvoiceHash: hash,
		Status:      resp.Status,
		Warnings:    resp.Warnings,
	}, nil
}

// ReportInvoiceNative builds, signs natively (no Docker), and reports.
func (s *Service) ReportInvoiceNative(inv *invoice.Invoice, privateKeyPEM, certBase64 string) (*ReportResult, error) {
	if !inv.IsSimplified() {
		return nil, fmt.Errorf("ReportInvoice is for simplified (B2C) invoices only")
	}

	privKey, err := zcrypto.ParsePrivateKey([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	cert, err := zcrypto.ParseCertificate(certBase64)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}

	// Generate XML
	xmlStr, err := inv.ToXML()
	if err != nil {
		return nil, fmt.Errorf("generate XML: %w", err)
	}

	// Sign natively
	signResult, err := zcrypto.SignInvoiceWithQR(
		xmlStr, privKey, cert, true,
		inv.Supplier.RegistrationName, inv.Supplier.VAT,
		inv.IssueDate, fmt.Sprintf("%.2f", inv.TotalWithTax()), fmt.Sprintf("%.2f", inv.TotalTax()),
	)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}

	// Submit to reporting API
	invoiceB64 := base64.StdEncoding.EncodeToString([]byte(signResult.SignedXML))
	req := models.InvoiceRequest{
		InvoiceHash: signResult.InvoiceHash,
		UUID:        inv.UUID,
		Invoice:     invoiceB64,
	}
	resp, err := s.Client.ReportInvoice(req)
	if err != nil {
		return nil, fmt.Errorf("report invoice: %w", err)
	}

	return &ReportResult{
		SignedXML:   signResult.SignedXML,
		InvoiceHash: signResult.InvoiceHash,
		QRCode:      signResult.QRCode,
		Status:      resp.Status,
		Warnings:    resp.Warnings,
	}, nil
}

// --- Flow C: Clear Standard Invoice (B2B) ---

// ClearResult holds the result of clearing an invoice.
type ClearResult struct {
	SignedXML   string
	ClearedXML  string // XML returned by ZATCA after clearance
	InvoiceHash string
	Status      string
	Warnings    []models.ErrorDetail
}

// ClearInvoice builds, signs, and clears a standard invoice (B2B).
// Uses SDK Docker for signing.
func (s *Service) ClearInvoice(inv *invoice.Invoice) (*ClearResult, error) {
	if !inv.IsStandard() {
		return nil, fmt.Errorf("ClearInvoice is for standard (B2B) invoices only")
	}

	// Generate XML
	xmlStr, err := inv.ToXML()
	if err != nil {
		return nil, fmt.Errorf("generate XML: %w", err)
	}

	// Sign via SDK
	signedXML, hash, err := s.SDK.SignInvoice(xmlStr)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}

	// Submit to clearance API
	invoiceB64 := base64.StdEncoding.EncodeToString([]byte(signedXML))
	req := models.InvoiceRequest{
		InvoiceHash: hash,
		UUID:        inv.UUID,
		Invoice:     invoiceB64,
	}
	resp, err := s.Client.ClearInvoice(req)
	if err != nil {
		return nil, fmt.Errorf("clear invoice: %w", err)
	}

	// Decode cleared invoice if provided
	var clearedXML string
	if resp.ClearedInvoice != "" {
		decoded, err := base64.StdEncoding.DecodeString(resp.ClearedInvoice)
		if err == nil {
			clearedXML = string(decoded)
		}
	}

	return &ClearResult{
		SignedXML:   signedXML,
		ClearedXML:  clearedXML,
		InvoiceHash: hash,
		Status:      resp.Status,
		Warnings:    resp.Warnings,
	}, nil
}

// ClearInvoiceNative builds, signs natively (no Docker), and clears.
func (s *Service) ClearInvoiceNative(inv *invoice.Invoice, privateKeyPEM, certBase64 string) (*ClearResult, error) {
	if !inv.IsStandard() {
		return nil, fmt.Errorf("ClearInvoice is for standard (B2B) invoices only")
	}

	privKey, err := zcrypto.ParsePrivateKey([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	cert, err := zcrypto.ParseCertificate(certBase64)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}

	xmlStr, err := inv.ToXML()
	if err != nil {
		return nil, fmt.Errorf("generate XML: %w", err)
	}

	signResult, err := zcrypto.SignInvoiceWithQR(
		xmlStr, privKey, cert, false,
		inv.Supplier.RegistrationName, inv.Supplier.VAT,
		inv.IssueDate, fmt.Sprintf("%.2f", inv.TotalWithTax()), fmt.Sprintf("%.2f", inv.TotalTax()),
	)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}

	invoiceB64 := base64.StdEncoding.EncodeToString([]byte(signResult.SignedXML))
	req := models.InvoiceRequest{
		InvoiceHash: signResult.InvoiceHash,
		UUID:        inv.UUID,
		Invoice:     invoiceB64,
	}
	resp, err := s.Client.ClearInvoice(req)
	if err != nil {
		return nil, fmt.Errorf("clear invoice: %w", err)
	}

	var clearedXML string
	if resp.ClearedInvoice != "" {
		decoded, err := base64.StdEncoding.DecodeString(resp.ClearedInvoice)
		if err == nil {
			clearedXML = string(decoded)
		}
	}

	return &ClearResult{
		SignedXML:   signResult.SignedXML,
		ClearedXML:  clearedXML,
		InvoiceHash: signResult.InvoiceHash,
		Status:      resp.Status,
		Warnings:    resp.Warnings,
	}, nil
}

// --- Helper ---

// pemToBase64 base64-encodes the entire PEM content, as required by ZATCA API.
func pemToBase64(pemStr string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(pemStr)))
}
