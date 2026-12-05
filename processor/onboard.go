package processor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/sdk"
	"github.com/zatca-go/zatca/secutil"
	"github.com/zatca-go/zatca/zatca"
)

const (
	// OnboardState values persisted in branch_zatca_config.onboard_state.
	OnboardStateNotStarted = "not_started"
	OnboardStateCSR        = "csr"
	OnboardStateCompliance = "compliance"
	OnboardStateInvoices   = "invoices"
	OnboardStateDone       = "done"
	OnboardStateFailed     = "failed"

	// ZATCAStatus values persisted in branch_zatca_config.zatca_status.
	ZATCAStatusActive    = 1
	ZATCAStatusNotActive = 3

	maxOnboardErrorBytes  = 1000
	onboardStateWriteWait = 5 * time.Second
)

// ErrAlreadyOnboarded is returned when a branch already holds a compliance
// certificate and must be explicitly revoked/cleared before re-onboarding.
var ErrAlreadyOnboarded = errors.New("onboarding already completed")

// Test seams for CSR generation and ZATCA onboarding steps 2-4.
var (
	generateOnboardCSR = func(svc *zatca.Service, csrCfg config.CSRConfig) (*sdk.CSRResult, error) {
		return svc.SDK.GenerateCSR(csrCfg)
	}
	runOnboardWithCSR = func(ctx context.Context, svc *zatca.Service, csrPEM, privateKey string, onStep func(string)) (*zatca.OnboardResult, error) {
		return svc.OnboardWithCSRProgressContext(ctx, csrPEM, privateKey, onStep)
	}
)

// OnboardBranch performs the full ZATCA onboarding for a branch:
// 1. Load branch + company info from DB
// 2. Build Taxpayer → CSR config
// 3. Generate CSR → Compliance CSID → 6 test invoices → Production CSID
// 4. Save all credentials back to the branch table
//
// The branch_zatca_config row is expected to be pre-populated by the
// backend (the user fills CSR fields + address through the UI). Those
// values take precedence over any company/store joins so what the user
// entered is what gets sent to ZATCA.
func OnboardBranch(db *sql.DB, baseCfg *config.Config, branchID int64, otp string, encKey *secutil.Key) error {
	return OnboardBranchContext(context.Background(), db, baseCfg, branchID, otp, encKey)
}

// OnboardBranchContext performs the full ZATCA onboarding for a branch using
// ctx for distributed tracing child spans and structured logging.
func OnboardBranchContext(ctx context.Context, db *sql.DB, baseCfg *config.Config, branchID int64, otp string, encKey *secutil.Key) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = observability.WithCorrelation(ctx, observability.Correlation{BranchID: branchID})
	if db == nil {
		return errors.New("database is not configured")
	}

	loadCtx, loadSpan := observability.Tracer().Start(
		ctx,
		"zatca.onboard.db_load",
		trace.WithAttributes(attribute.Int64("branch.id", branchID)),
	)
	branch, err := loadOnboardBranchContext(loadCtx, db, branchID, encKey)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		loadSpan.RecordError(scrubbed)
		loadSpan.SetStatus(codes.Error, scrubbed.Error())
		loadSpan.End()
		if branch != nil && !branch.alreadyOnboarded() {
			persistOnboardFailure(ctx, db, branchID, err, otp)
		}
		return err
	}
	loadSpan.SetStatus(codes.Ok, "")
	loadSpan.End()

	// Step 1 guard: refuse re-onboarding an already-onboarded branch BEFORE
	// writing onboard_state, last_error, or zatca_private_key so active
	// branches (compliance cert, zatca_status=1, or production credentials)
	// are never downgraded or overwritten.
	//
	// A CSR is single-shot at ZATCA: once it has been exchanged for a
	// Compliance CSID, submitting the same CSR again returns HTTP 409
	// ("Compliance transaction was submitted/generated before"), regardless
	// of which OTP is attached. So the only safe time to reuse a stored
	// CSR is when onboarding actually completed. If there's a stored CSR
	// without active/completed credentials, the previous attempt either
	// succeeded without our catching the result, or burned the CSR on ZATCA's
	// side. In both cases the right move on a fresh OTP is to generate a new CSR.
	if branch.alreadyOnboarded() {
		return fmt.Errorf("branch %d: %w (existing active ZATCA configuration present); revoke and clear branch_zatca_config to re-onboard", branchID, ErrAlreadyOnboarded)
	}

	// Mark onboarding started and clear any stale last_error from prior attempts
	// before validation/CSR work so validation errors also transition cleanly
	// from csr -> failed with a fresh last_error.
	if err := saveOnboardState(ctx, db, branchID, OnboardStateCSR, ""); err != nil {
		slog.WarnContext(ctx, "failed to persist initial onboard state",
			"step", "onboard_state",
			"onboard_state", OnboardStateCSR,
			"status", "warn",
			"error", observability.ScrubErrorString(err),
		)
	}

	fail := func(cause error, secrets ...string) error {
		allSecrets := make([]string, 0, len(secrets)+1)
		allSecrets = append(allSecrets, otp)
		allSecrets = append(allSecrets, secrets...)
		persistOnboardFailure(ctx, db, branchID, cause, allSecrets...)
		return cause
	}

	if baseCfg == nil {
		return fail(errors.New("onboarding config is not configured"))
	}
	if encKey == nil {
		return fail(errors.New("encryption key is not configured"))
	}

	tp := branch.taxpayer()
	if err := tp.Validate(); err != nil {
		return fail(fmt.Errorf("branch %d: %w", branchID, err))
	}
	// LocationCode ("csr.location.address") must be a 4 alpha + 4 digit
	// short address per ZATCA. The default of all-zeros is a known
	// rejection; require the user to set it explicitly.
	if branch.CSRLocation == "" {
		return fail(fmt.Errorf("branch %d: csr_location is required (4 letters + 4 digits, e.g. RRRD2929)", branchID))
	}

	// Reuse the EGS identity (TIN + UUID) once it has been generated, so
	// retries don't register a different device with ZATCA.
	if branch.CSRTIN != "" {
		tp.TIN = branch.CSRTIN
	}
	if branch.CSRComputerNumber != "" {
		tp.ComputerNumber = branch.CSRComputerNumber
	}

	cfg := tp.Config(baseCfg.Env, otp)
	cfg.ProviderEndpoint = baseCfg.ProviderEndpoint
	svc := zatca.New(cfg)

	slog.InfoContext(ctx, "starting branch onboarding",
		"step", "onboard",
		"status", "started",
		"company", branch.CompanyName,
		"branch", branch.BranchName,
		"vat", branch.VATReg,
		"env", string(cfg.Env),
	)

	var csrPEM, privateKey string
	if branch.ExistingCSR != "" {
		slog.InfoContext(ctx, "discarding stale CSR without compliance cert; generating fresh CSR",
			"step", "csr_generate",
			"status", "retrying",
		)
	}

	csrCtx, csrSpan := observability.Tracer().Start(
		ctx,
		"zatca.onboard.csr_generate",
		trace.WithAttributes(
			attribute.Int64("branch.id", branchID),
			attribute.String("zatca.env", string(cfg.Env)),
		),
	)
	csrResult, err := generateOnboardCSR(svc, cfg.CSR)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp)
		csrSpan.RecordError(scrubbed)
		csrSpan.SetStatus(codes.Error, scrubbed.Error())
		csrSpan.End()
		return fail(fmt.Errorf("step 1 (generate CSR): %w", err))
	}
	csrPEM = csrResult.CSR
	privateKey = csrResult.PrivateKey
	// Persist CSR + key immediately so a failure later can be debugged
	// without re-running CSR generation.
	encKey2, err := encKey.Encrypt(privateKey)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey)
		csrSpan.RecordError(scrubbed)
		csrSpan.SetStatus(codes.Error, scrubbed.Error())
		csrSpan.End()
		return fail(fmt.Errorf("step 1 (encrypt private key): %w", err), privateKey)
	}
	if err := saveOnboardCSRContext(csrCtx, db, branchID, cfg, csrPEM, encKey2, tp.TIN, tp.ComputerNumber); err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey)
		csrSpan.RecordError(scrubbed)
		csrSpan.SetStatus(codes.Error, scrubbed.Error())
		csrSpan.End()
		return fail(fmt.Errorf("step 1 (persist CSR): %w", err), privateKey)
	}
	csrSpan.SetStatus(codes.Ok, "")
	csrSpan.End()
	svc.SDK.SetCredentials(privateKey, "")

	// Run the rest of onboarding (compliance CSID → 6 invoices → production CSID)
	// using the already-generated key. saveOnboardCSRContext already moved
	// onboard_state to "compliance", so onStep persists subsequent transitions
	// (e.g. "invoices") on a best-effort basis without aborting an issued CSID.
	currentState := OnboardStateCompliance
	result, err := runOnboardWithCSR(ctx, svc, csrPEM, privateKey, func(step string) {
		if step == "" || step == currentState {
			return
		}
		if serr := saveOnboardState(ctx, db, branchID, step, ""); serr != nil {
			slog.WarnContext(ctx, "failed to persist intermediate onboard state",
				"step", "onboard_state",
				"onboard_state", step,
				"status", "warn",
				"error", observability.ScrubErrorString(serr),
			)
			return
		}
		currentState = step
	})
	if err != nil {
		return fail(fmt.Errorf("onboarding failed: %w", err), privateKey, svc.Config.CompliancePassword, svc.Config.ProductionPassword)
	}

	slog.InfoContext(ctx, "ZATCA onboarding succeeded; saving encrypted credentials",
		"step", "db_save",
		"status", "started",
	)

	saveCtx, saveSpan := observability.Tracer().Start(
		ctx,
		"zatca.onboard.db_save",
		trace.WithAttributes(attribute.Int64("branch.id", branchID)),
	)
	encPriv, err := encKey.Encrypt(privateKey)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey, result.ComplianceSecret, result.ProductionSecret)
		saveSpan.RecordError(scrubbed)
		saveSpan.SetStatus(codes.Error, scrubbed.Error())
		saveSpan.End()
		return fail(fmt.Errorf("encrypt private key: %w", err), privateKey, result.ComplianceSecret, result.ProductionSecret)
	}
	encCompSecret, err := encKey.Encrypt(result.ComplianceSecret)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey, result.ComplianceSecret, result.ProductionSecret)
		saveSpan.RecordError(scrubbed)
		saveSpan.SetStatus(codes.Error, scrubbed.Error())
		saveSpan.End()
		return fail(fmt.Errorf("encrypt compliance secret: %w", err), privateKey, result.ComplianceSecret, result.ProductionSecret)
	}
	encProdSecret, err := encKey.Encrypt(result.ProductionSecret)
	if err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey, result.ComplianceSecret, result.ProductionSecret)
		saveSpan.RecordError(scrubbed)
		saveSpan.SetStatus(codes.Error, scrubbed.Error())
		saveSpan.End()
		return fail(fmt.Errorf("encrypt production secret: %w", err), privateKey, result.ComplianceSecret, result.ProductionSecret)
	}

	credQ := `INSERT INTO branch_zatca_config
		(branch_id, csr_org_identifier, csr_org_unit, csr_org_name, csr_country, csr_location, business_category, seller_vat, seller_crn, street, building, district, postal_code, zatca_csr, zatca_private_key, zatca_compliance_certificate, zatca_compliance_secret, zatca_compliance_request_id, zatca_production_username, zatca_production_password, zatca_production_request_id, zatca_status, onboard_state, last_error, zatca_registered_at, zatca_onboarded_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 'done', NULL, NOW(), NOW())
	ON DUPLICATE KEY UPDATE
		csr_org_identifier = VALUES(csr_org_identifier),
		csr_org_unit = VALUES(csr_org_unit),
		csr_org_name = VALUES(csr_org_name),
		csr_country = VALUES(csr_country),
		csr_location = VALUES(csr_location),
		business_category = VALUES(business_category),
		seller_vat = VALUES(seller_vat),
		seller_crn = VALUES(seller_crn),
		street = VALUES(street),
		building = VALUES(building),
		district = VALUES(district),
		postal_code = VALUES(postal_code),
		zatca_csr = VALUES(zatca_csr),
		zatca_private_key = VALUES(zatca_private_key),
		zatca_compliance_certificate = VALUES(zatca_compliance_certificate),
		zatca_compliance_secret = VALUES(zatca_compliance_secret),
		zatca_compliance_request_id = VALUES(zatca_compliance_request_id),
		zatca_production_username = VALUES(zatca_production_username),
		zatca_production_password = VALUES(zatca_production_password),
		zatca_production_request_id = VALUES(zatca_production_request_id),
		zatca_status = 1,
		onboard_state = 'done',
		last_error = NULL,
		zatca_registered_at = NOW(),
		zatca_onboarded_at = NOW()`

	if _, err := db.ExecContext(saveCtx, credQ,
		branchID,
		cfg.CSR.OrgIdentifier,
		cfg.CSR.OrgUnit,
		cfg.CSR.OrgName,
		cfg.CSR.Country,
		cfg.CSR.Location,
		cfg.CSR.BusinessCategory,
		branch.VATReg,
		branch.CRN,
		branch.Street,
		branch.Building,
		branch.District,
		branch.PostalCode,
		csrPEM,
		encPriv,
		result.ComplianceCert,
		encCompSecret,
		result.ComplianceRequestID,
		result.ProductionCert,
		encProdSecret,
		result.ProductionRequestID,
	); err != nil {
		scrubbed := observability.ScrubErrorWithValues(err, otp, privateKey, result.ComplianceSecret, result.ProductionSecret)
		saveSpan.RecordError(scrubbed)
		saveSpan.SetStatus(codes.Error, scrubbed.Error())
		saveSpan.End()
		return fail(fmt.Errorf("save credentials to DB: %w", err), privateKey, result.ComplianceSecret, result.ProductionSecret)
	}
	saveSpan.SetStatus(codes.Ok, "")
	saveSpan.End()

	slog.InfoContext(ctx, "branch ZATCA registration complete",
		"step", "db_save",
		"status", "ok",
	)
	return nil
}

// onboardBranchData holds the data loaded from the DB for onboarding.
type onboardBranchData struct {
	CompanyName   string
	CompanyNameAR string
	VATReg        string
	CRN           string
	BranchName    string
	Street        string
	Building      string
	District      string
	City          string
	PostalCode    string
	Country       string
	BusinessCat   string
	CSRLocation   string

	// Stable EGS identity, persisted across retries.
	CSRTIN            string
	CSRComputerNumber string

	// Existing CSR / private key (if a previous onboard attempt already
	// generated them). Empty when this is a fresh onboard.
	ExistingCSR        string
	ExistingPrivateKey string

	// Already-onboarded indicators used to refuse redundant onboard attempts
	// instead of overwriting live signing keys or hitting ZATCA's 409 dedup.
	ComplianceCert     string
	ZATCAStatus        int
	ProductionUsername string
}

func (b *onboardBranchData) alreadyOnboarded() bool {
	return b != nil && (b.ComplianceCert != "" || b.ZATCAStatus == ZATCAStatusActive || b.ProductionUsername != "")
}

func (b *onboardBranchData) taxpayer() *config.Taxpayer {
	return &config.Taxpayer{
		CompanyName:      b.CompanyName,
		CompanyNameAR:    b.CompanyNameAR,
		VATNumber:        b.VATReg,
		CRN:              b.CRN,
		BranchName:       b.BranchName,
		BusinessCategory: b.BusinessCat,
		Street:           b.Street,
		Building:         b.Building,
		District:         b.District,
		City:             b.City,
		PostalCode:       b.PostalCode,
		Country:          b.Country,
		LocationCode:     b.CSRLocation,
	}
}

// loadOnboardBranchContext reads everything we need to onboard a branch.
// branch_zatca_config is the authoritative source for the CSR-facing
// fields (the user filled them through the backend UI). The company/store
// join is used purely as a fallback so this still works for branches
// where the row hasn't been pre-populated.
func loadOnboardBranchContext(ctx context.Context, db *sql.DB, branchID int64, encKey *secutil.Key) (*onboardBranchData, error) {
	q := `SELECT
		COALESCE(c.name, '') AS company_name,
		COALESCE(c.name_ar, '') AS company_name_ar,
		COALESCE(c.vat_registration_number, '') AS company_vat,
		COALESCE(c.commercial_registration_number, '') AS company_crn,
		COALESCE(b.name, '') AS branch_name,
		COALESCE(s.street_name, '') AS s_street,
		COALESCE(s.building_number, '') AS s_building,
		COALESCE(s.district, '') AS s_district,
		COALESCE(s.city, '') AS s_city,
		COALESCE(s.postal_code, '') AS s_postal,
		COALESCE(s.country, 'SA') AS s_country,
		COALESCE(c.business_category, 'Supply activities') AS company_biz_cat,
		COALESCE(bz.csr_org_identifier, '') AS bz_org_id,
		COALESCE(bz.csr_org_unit, '') AS bz_org_unit,
		COALESCE(bz.csr_org_name, '') AS bz_org_name,
		COALESCE(bz.csr_country, '') AS bz_country,
		COALESCE(bz.csr_location, '') AS bz_location,
		COALESCE(bz.business_category, '') AS bz_biz_cat,
		COALESCE(bz.seller_vat, '') AS bz_vat,
		COALESCE(bz.seller_crn, '') AS bz_crn,
		COALESCE(bz.street, '') AS bz_street,
		COALESCE(bz.building, '') AS bz_building,
		COALESCE(bz.district, '') AS bz_district,
		COALESCE(bz.postal_code, '') AS bz_postal,
		COALESCE(bz.zatca_csr, '') AS bz_csr,
		COALESCE(bz.zatca_private_key, '') AS bz_priv,
		COALESCE(bz.csr_tin, '') AS bz_tin,
		COALESCE(bz.csr_computer_number, '') AS bz_uuid,
		COALESCE(bz.zatca_compliance_certificate, '') AS bz_comp_cert,
		COALESCE(bz.zatca_status, 3) AS bz_status,
		COALESCE(bz.zatca_production_username, '') AS bz_prod_user
	FROM branches b
	JOIN company c ON c.id = b.company_id
	LEFT JOIN store s ON s.id = (
		SELECT s2.id FROM store s2 WHERE s2.branch_id = b.id ORDER BY s2.id LIMIT 1
	)
	LEFT JOIN branch_zatca_config bz ON bz.branch_id = b.id
	WHERE b.id = ?`

	var (
		companyName, companyNameAR, companyVAT, companyCRN, branchName      string
		sStreet, sBuilding, sDistrict, sCity, sPostal, sCountry, companyBiz string
		bzOrgID, bzOrgUnit, bzOrgName, bzCountry, bzLocation, bzBiz         string
		bzVAT, bzCRN, bzStreet, bzBuilding, bzDistrict, bzPostal            string
		bzCSR, bzPriv, bzTIN, bzUUID, bzCompCert, bzProdUser                string
		bzStatus                                                            int
	)
	err := db.QueryRowContext(ctx, q, branchID).Scan(
		&companyName, &companyNameAR, &companyVAT, &companyCRN, &branchName,
		&sStreet, &sBuilding, &sDistrict, &sCity, &sPostal, &sCountry, &companyBiz,
		&bzOrgID, &bzOrgUnit, &bzOrgName, &bzCountry, &bzLocation, &bzBiz,
		&bzVAT, &bzCRN, &bzStreet, &bzBuilding, &bzDistrict, &bzPostal,
		&bzCSR, &bzPriv, &bzTIN, &bzUUID, &bzCompCert, &bzStatus, &bzProdUser,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("branch %d not found", branchID)
		}
		return nil, fmt.Errorf("load branch %d: %w", branchID, err)
	}

	pick := func(primary, fallback string) string {
		if primary != "" {
			return primary
		}
		return fallback
	}

	d := &onboardBranchData{
		CompanyName:        pick(bzOrgName, companyName),
		CompanyNameAR:      companyNameAR,
		VATReg:             pick(bzVAT, companyVAT),
		CRN:                pick(bzCRN, companyCRN),
		BranchName:         pick(bzOrgUnit, branchName),
		BusinessCat:        pick(bzBiz, companyBiz),
		Street:             pick(bzStreet, sStreet),
		Building:           pick(bzBuilding, sBuilding),
		District:           pick(bzDistrict, sDistrict),
		City:               sCity,
		PostalCode:         pick(bzPostal, sPostal),
		Country:            pick(bzCountry, sCountry),
		CSRLocation:        bzLocation,
		CSRTIN:             bzTIN,
		CSRComputerNumber:  bzUUID,
		ExistingCSR:        bzCSR,
		ComplianceCert:     bzCompCert,
		ZATCAStatus:        bzStatus,
		ProductionUsername: bzProdUser,
	}

	if bzPriv != "" {
		if encKey == nil {
			return d, errors.New("encryption key is not configured")
		}
		dec, derr := encKey.Decrypt(bzPriv)
		if derr != nil {
			return d, fmt.Errorf("decrypt existing private key: %w", derr)
		}
		d.ExistingPrivateKey = dec
	}

	return d, nil
}

// MarkOnboardStartedContext clears stale failed/last_error state and transitions
// an existing non-onboarded branch_zatca_config row to "csr" before an
// onboarding request is acknowledged to the caller. Already-active rows
// (zatca_status = 1) or rows with a compliance certificate or production
// username are left untouched.
func MarkOnboardStartedContext(ctx context.Context, db *sql.DB, branchID int64) error {
	if db == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q := `UPDATE branch_zatca_config
	SET onboard_state = 'csr', last_error = NULL
	WHERE branch_id = ?
	  AND zatca_status <> 1
	  AND COALESCE(zatca_compliance_certificate, '') = ''
	  AND COALESCE(zatca_production_username, '') = ''`
	_, err := db.ExecContext(ctx, q, branchID)
	return err
}

// saveOnboardState persists the branch's onboarding lifecycle state and optional
// sanitized error message without modifying zatca_status or stored credentials.
// An empty lastErr clears branch_zatca_config.last_error to SQL NULL.
func saveOnboardState(ctx context.Context, db *sql.DB, branchID int64, state, lastErr string) error {
	if db == nil {
		return errors.New("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errVal sql.NullString
	if lastErr != "" {
		errVal = sql.NullString{String: lastErr, Valid: true}
	}
	q := `INSERT INTO branch_zatca_config (branch_id, onboard_state, last_error)
	VALUES (?, ?, ?)
	ON DUPLICATE KEY UPDATE
		onboard_state = VALUES(onboard_state),
		last_error = VALUES(last_error)`
	_, err := db.ExecContext(ctx, q, branchID, state, errVal)
	return err
}

func persistOnboardFailure(ctx context.Context, db *sql.DB, branchID int64, cause error, secrets ...string) {
	if db == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	msg := sanitizeOnboardError(cause, secrets...)
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), onboardStateWriteWait)
	defer cancel()
	if err := saveOnboardState(failCtx, db, branchID, OnboardStateFailed, msg); err != nil {
		slog.WarnContext(ctx, "failed to persist failed onboard state",
			"step", "onboard_state",
			"onboard_state", OnboardStateFailed,
			"status", "warn",
			"error", observability.ScrubErrorString(err),
		)
	}
}

// sanitizeOnboardError produces a bounded, secret-scrubbed message safe to
// store in branch_zatca_config.last_error and return to operators/UI.
func sanitizeOnboardError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	expanded := make([]string, 0, len(secrets)*2)
	for _, secret := range secrets {
		trimmed := strings.TrimSpace(secret)
		if trimmed == "" {
			continue
		}
		expanded = append(expanded, trimmed)
		if body := stripPEMBody(trimmed); len(body) >= 16 && body != trimmed {
			expanded = append(expanded, body)
		}
	}

	msg := strings.TrimSpace(observability.ScrubWithValues(err.Error(), expanded...))
	if msg == "" {
		return "onboarding failed"
	}
	return truncateUTF8Bytes(msg, maxOnboardErrorBytes)
}

func stripPEMBody(s string) string {
	if !strings.Contains(s, "-----BEGIN ") {
		return ""
	}
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "-----BEGIN ") || strings.HasPrefix(t, "-----END ") {
			continue
		}
		b.WriteString(t)
	}
	return b.String()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	cut := 0
	for idx := range s {
		if idx > limit {
			break
		}
		cut = idx
	}
	if cut == 0 && !utf8.ValidString(s) {
		return ellipsis
	}
	return strings.TrimRight(s[:cut], " \t\r\n") + ellipsis
}

// saveOnboardCSRContext persists the CSR + encrypted private key after step 1
// and transitions onboard_state to "compliance" with last_error cleared.
func saveOnboardCSRContext(ctx context.Context, db *sql.DB, branchID int64, cfg *config.Config, csrPEM, encryptedPrivateKey, tin, computerNumber string) error {
	q := `INSERT INTO branch_zatca_config
		(branch_id, csr_org_identifier, csr_org_unit, csr_org_name, csr_country, csr_location, business_category, zatca_csr, zatca_private_key, csr_tin, csr_computer_number, onboard_state, last_error)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'compliance', NULL)
	ON DUPLICATE KEY UPDATE
		csr_org_identifier = VALUES(csr_org_identifier),
		csr_org_unit = VALUES(csr_org_unit),
		csr_org_name = VALUES(csr_org_name),
		csr_country = VALUES(csr_country),
		csr_location = VALUES(csr_location),
		business_category = VALUES(business_category),
		zatca_csr = VALUES(zatca_csr),
		zatca_private_key = VALUES(zatca_private_key),
		csr_tin = VALUES(csr_tin),
		csr_computer_number = VALUES(csr_computer_number),
		onboard_state = 'compliance',
		last_error = NULL`
	_, err := db.ExecContext(ctx, q, branchID,
		cfg.CSR.OrgIdentifier, cfg.CSR.OrgUnit, cfg.CSR.OrgName, cfg.CSR.Country,
		cfg.CSR.Location, cfg.CSR.BusinessCategory,
		csrPEM, encryptedPrivateKey, tin, computerNumber,
	)
	return err
}
