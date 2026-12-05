package processor

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/sdk"
	"github.com/zatca-go/zatca/secutil"
	"github.com/zatca-go/zatca/zatca"
)

type onboardBranchFixtureRow struct {
	exists        bool
	companyName   string
	companyNameAR string
	companyVAT    string
	companyCRN    string
	branchName    string
	street        string
	building      string
	district      string
	city          string
	postalCode    string
	country       string
	bizCat        string

	// branch_zatca_config columns
	hasConfig           bool
	csrLocation         string
	csr                 string
	privateKey          string
	tin                 string
	computerNumber      string
	complianceCert      string
	complianceSecret    string
	complianceRequestID string
	productionUsername  string
	productionPassword  string
	productionRequestID string
	zatcaStatus         int
	onboardState        string
	lastError           sql.NullString
	registeredAtSet     bool
	onboardedAtSet      bool
}

type onboardStateRecord struct {
	op            string
	onboardState  string
	lastError     sql.NullString
	zatcaStatus   int
	onboardedSet  bool
	registeredSet bool
}

type onboardFakeDB struct {
	mu              sync.Mutex
	branches        map[int64]*onboardBranchFixtureRow
	history         []onboardStateRecord
	execQueries     []string
	failOnState     map[string]error
	lastExecHasDead bool
}

func newOnboardFakeDB(t *testing.T, rows map[int64]*onboardBranchFixtureRow) (*sql.DB, *onboardFakeDB) {
	t.Helper()
	fake := &onboardFakeDB{
		branches:    rows,
		failOnState: map[string]error{},
	}
	db := sql.OpenDB(onboardFakeConnector{fake: fake})
	t.Cleanup(func() { _ = db.Close() })
	return db, fake
}

func validOnboardBranchRow() *onboardBranchFixtureRow {
	return &onboardBranchFixtureRow{
		exists:        true,
		companyName:   "Acme Trading LLC",
		companyNameAR: "شركة أكمي للتجارة",
		companyVAT:    "310175397400003",
		companyCRN:    "1010123456",
		branchName:    "Riyadh Main",
		street:        "King Fahd Rd",
		building:      "1234",
		district:      "Olaya",
		city:          "Riyadh",
		postalCode:    "12211",
		country:       "SA",
		bizCat:        "Supply activities",
		hasConfig:     true,
		csrLocation:   "RRRD2929",
		zatcaStatus:   ZATCAStatusNotActive,
		onboardState:  OnboardStateNotStarted,
	}
}

func onboardTestKey(t *testing.T) *secutil.Key {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	key, err := secutil.NewKey(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatalf("secutil.NewKey: %v", err)
	}
	return key
}

type onboardFakeConnector struct{ fake *onboardFakeDB }

func (c onboardFakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &onboardFakeConn{fake: c.fake}, nil
}

func (c onboardFakeConnector) Driver() driver.Driver { return onboardFakeDriver{fake: c.fake} }

type onboardFakeDriver struct{ fake *onboardFakeDB }

func (d onboardFakeDriver) Open(string) (driver.Conn, error) {
	return &onboardFakeConn{fake: d.fake}, nil
}

type onboardFakeConn struct{ fake *onboardFakeDB }

func (*onboardFakeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (*onboardFakeConn) Close() error                        { return nil }
func (*onboardFakeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c *onboardFakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.fake.mu.Lock()
	defer c.fake.mu.Unlock()

	if !strings.Contains(query, "FROM branches b") {
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("expected 1 branch_id arg, got %d", len(args))
	}
	branchID, ok := args[0].Value.(int64)
	if !ok {
		return nil, fmt.Errorf("branch_id arg has type %T", args[0].Value)
	}
	row, exists := c.fake.branches[branchID]
	if !exists || !row.exists {
		return &onboardSingleRow{done: true}, nil
	}
	bzStatus := int64(ZATCAStatusNotActive)
	if row.hasConfig {
		bzStatus = int64(row.zatcaStatus)
	}
	vals := []driver.Value{
		row.companyName,
		row.companyNameAR,
		row.companyVAT,
		row.companyCRN,
		row.branchName,
		row.street,
		row.building,
		row.district,
		row.city,
		row.postalCode,
		row.country,
		row.bizCat,
		"", // bz_org_id
		"", // bz_org_unit
		"", // bz_org_name
		"", // bz_country
		row.csrLocation,
		"", // bz_biz_cat
		"", // bz_vat
		"", // bz_crn
		"", // bz_street
		"", // bz_building
		"", // bz_district
		"", // bz_postal
		row.csr,
		row.privateKey,
		row.tin,
		row.computerNumber,
		row.complianceCert,
		bzStatus,
		row.productionUsername,
	}
	return &onboardSingleRow{values: vals}, nil
}

func (c *onboardFakeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.fake.mu.Lock()
	defer c.fake.mu.Unlock()

	_, c.fake.lastExecHasDead = ctx.Deadline()
	c.fake.execQueries = append(c.fake.execQueries, query)

	if len(args) < 1 {
		return nil, fmt.Errorf("missing branch_id argument in exec: %s", query)
	}
	branchID, ok := args[0].Value.(int64)
	if !ok {
		return nil, fmt.Errorf("first exec arg has type %T, want int64", args[0].Value)
	}
	row, exists := c.fake.branches[branchID]
	if !exists || !row.exists {
		if strings.HasPrefix(strings.TrimSpace(query), "UPDATE branch_zatca_config") {
			return driver.RowsAffected(0), nil
		}
		return nil, fmt.Errorf("foreign key violation: branch %d does not exist", branchID)
	}

	switch {
	case strings.HasPrefix(strings.TrimSpace(query), "UPDATE branch_zatca_config"):
		if len(args) != 1 {
			return nil, fmt.Errorf("MarkOnboardStartedContext expected 1 arg, got %d", len(args))
		}
		for _, fragment := range []string{
			"SET onboard_state = 'csr', last_error = NULL",
			"WHERE branch_id = ?",
			"AND zatca_status <> 1",
			"AND COALESCE(zatca_compliance_certificate, '') = ''",
			"AND COALESCE(zatca_production_username, '') = ''",
		} {
			if !strings.Contains(query, fragment) {
				return nil, fmt.Errorf("MarkOnboardStartedContext SQL missing %q: %s", fragment, query)
			}
		}
		if !row.hasConfig || row.zatcaStatus == ZATCAStatusActive || row.complianceCert != "" || row.productionUsername != "" {
			return driver.RowsAffected(0), nil
		}
		row.onboardState = OnboardStateCSR
		row.lastError = sql.NullString{}
		c.fake.history = append(c.fake.history, onboardStateRecord{
			op:            "markOnboardStarted",
			onboardState:  row.onboardState,
			lastError:     row.lastError,
			zatcaStatus:   row.zatcaStatus,
			onboardedSet:  row.onboardedAtSet,
			registeredSet: row.registeredAtSet,
		})
		return driver.RowsAffected(1), nil

	case strings.Contains(query, "(branch_id, onboard_state, last_error)"):
		if len(args) != 3 {
			return nil, fmt.Errorf("saveOnboardState expected 3 args, got %d", len(args))
		}
		state, _ := args[1].Value.(string)
		if injectErr := c.fake.failOnState[state]; injectErr != nil {
			return nil, injectErr
		}
		if !row.hasConfig {
			row.hasConfig = true
			row.zatcaStatus = ZATCAStatusNotActive
		}
		row.onboardState = state
		if args[2].Value == nil {
			row.lastError = sql.NullString{}
		} else {
			row.lastError = sql.NullString{String: fmt.Sprint(args[2].Value), Valid: true}
		}
		c.fake.history = append(c.fake.history, onboardStateRecord{
			op:            "saveOnboardState",
			onboardState:  row.onboardState,
			lastError:     row.lastError,
			zatcaStatus:   row.zatcaStatus,
			onboardedSet:  row.onboardedAtSet,
			registeredSet: row.registeredAtSet,
		})
		return driver.RowsAffected(1), nil

	case strings.Contains(query, "csr_computer_number, onboard_state, last_error"):
		if len(args) != 11 {
			return nil, fmt.Errorf("saveOnboardCSRContext expected 11 args, got %d", len(args))
		}
		if !strings.Contains(query, "'compliance', NULL") || !strings.Contains(query, "onboard_state = 'compliance'") || !strings.Contains(query, "last_error = NULL") {
			return nil, fmt.Errorf("saveOnboardCSRContext SQL missing compliance/NULL updates: %s", query)
		}
		if !row.hasConfig {
			row.hasConfig = true
			row.zatcaStatus = ZATCAStatusNotActive
		}
		row.csr, _ = args[7].Value.(string)
		row.privateKey, _ = args[8].Value.(string)
		row.tin, _ = args[9].Value.(string)
		row.computerNumber, _ = args[10].Value.(string)
		row.onboardState = OnboardStateCompliance
		row.lastError = sql.NullString{}
		c.fake.history = append(c.fake.history, onboardStateRecord{
			op:            "saveOnboardCSR",
			onboardState:  row.onboardState,
			lastError:     row.lastError,
			zatcaStatus:   row.zatcaStatus,
			onboardedSet:  row.onboardedAtSet,
			registeredSet: row.registeredAtSet,
		})
		return driver.RowsAffected(1), nil

	case strings.Contains(query, "zatca_production_request_id, zatca_status, onboard_state, last_error, zatca_registered_at, zatca_onboarded_at"):
		if len(args) != 21 {
			return nil, fmt.Errorf("credQ expected 21 args, got %d", len(args))
		}
		for _, fragment := range []string{
			"1, 'done', NULL, NOW(), NOW()",
			"zatca_status = 1",
			"onboard_state = 'done'",
			"last_error = NULL",
			"zatca_registered_at = NOW()",
			"zatca_onboarded_at = NOW()",
		} {
			if !strings.Contains(query, fragment) {
				return nil, fmt.Errorf("credQ SQL missing %q: %s", fragment, query)
			}
		}
		row.hasConfig = true
		row.csr, _ = args[13].Value.(string)
		row.privateKey, _ = args[14].Value.(string)
		row.complianceCert, _ = args[15].Value.(string)
		row.complianceSecret, _ = args[16].Value.(string)
		row.complianceRequestID, _ = args[17].Value.(string)
		row.productionUsername, _ = args[18].Value.(string)
		row.productionPassword, _ = args[19].Value.(string)
		row.productionRequestID, _ = args[20].Value.(string)
		row.zatcaStatus = ZATCAStatusActive
		row.onboardState = OnboardStateDone
		row.lastError = sql.NullString{}
		row.registeredAtSet = true
		row.onboardedAtSet = true
		c.fake.history = append(c.fake.history, onboardStateRecord{
			op:            "saveCredentials",
			onboardState:  row.onboardState,
			lastError:     row.lastError,
			zatcaStatus:   row.zatcaStatus,
			onboardedSet:  row.onboardedAtSet,
			registeredSet: row.registeredAtSet,
		})
		return driver.RowsAffected(1), nil

	default:
		return nil, fmt.Errorf("unexpected exec SQL: %s", query)
	}
}

type onboardSingleRow struct {
	values []driver.Value
	done   bool
}

func (r *onboardSingleRow) Columns() []string {
	cols := make([]string, 31)
	for i := range cols {
		cols[i] = fmt.Sprintf("c%d", i)
	}
	return cols
}

func (r *onboardSingleRow) Close() error { return nil }

func (r *onboardSingleRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.values)
	return nil
}

func stubOnboardSeams(
	t *testing.T,
	csrFn func(*zatca.Service, config.CSRConfig) (*sdk.CSRResult, error),
	onboardFn func(context.Context, *zatca.Service, string, string, func(string)) (*zatca.OnboardResult, error),
) {
	t.Helper()
	origCSR := generateOnboardCSR
	origRun := runOnboardWithCSR
	t.Cleanup(func() {
		generateOnboardCSR = origCSR
		runOnboardWithCSR = origRun
	})
	if csrFn != nil {
		generateOnboardCSR = csrFn
	}
	if onboardFn != nil {
		runOnboardWithCSR = onboardFn
	}
}

func TestOnboardBranchLifecycleHappyPath(t *testing.T) {
	row := validOnboardBranchRow()
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
	key := onboardTestKey(t)

	const (
		fakeCSR       = "-----BEGIN CERTIFICATE REQUEST-----\nFAKECSR\n-----END CERTIFICATE REQUEST-----"
		fakePrivKey   = "-----BEGIN EC PRIVATE KEY-----\nFAKEPRIVKEY\n-----END EC PRIVATE KEY-----"
		compCert      = "Y29tcC1jZXJ0"
		compSecret    = "comp-secret-123"
		prodCert      = "cHJvZC1jZXJ0"
		prodSecret    = "prod-secret-456"
		compRequestID = "1001"
		prodRequestID = "2002"
	)

	stubOnboardSeams(
		t,
		func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
			return &sdk.CSRResult{CSR: fakeCSR, PrivateKey: fakePrivKey}, nil
		},
		func(_ context.Context, _ *zatca.Service, csrPEM, privateKey string, onStep func(string)) (*zatca.OnboardResult, error) {
			if csrPEM != fakeCSR || privateKey != fakePrivKey {
				t.Fatalf("unexpected CSR/key passed to runOnboardWithCSR")
			}
			onStep(zatca.OnboardStepCompliance)
			onStep(zatca.OnboardStepInvoices)
			return &zatca.OnboardResult{
				ComplianceCert:      compCert,
				ComplianceSecret:    compSecret,
				ComplianceRequestID: compRequestID,
				ProductionCert:      prodCert,
				ProductionSecret:    prodSecret,
				ProductionRequestID: prodRequestID,
			}, nil
		},
	)

	err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, "123456", key)
	if err != nil {
		t.Fatalf("OnboardBranchContext() error = %v", err)
	}

	gotStates := make([]string, 0, len(fake.history))
	for _, rec := range fake.history {
		gotStates = append(gotStates, rec.onboardState)
		if rec.lastError.Valid {
			t.Errorf("step %s (%s) unexpectedly set last_error = %q; want SQL NULL", rec.op, rec.onboardState, rec.lastError.String)
		}
	}
	wantStates := []string{
		OnboardStateCSR,
		OnboardStateCompliance,
		OnboardStateInvoices,
		OnboardStateDone,
	}
	if !reflect.DeepEqual(gotStates, wantStates) {
		t.Fatalf("onboard_state transitions = %v; want %v", gotStates, wantStates)
	}

	// Final persisted row assertions.
	if row.zatcaStatus != ZATCAStatusActive {
		t.Fatalf("zatca_status = %d; want %d", row.zatcaStatus, ZATCAStatusActive)
	}
	if row.onboardState != OnboardStateDone {
		t.Fatalf("onboard_state = %q; want %q", row.onboardState, OnboardStateDone)
	}
	if row.lastError.Valid {
		t.Fatalf("last_error = %q; want SQL NULL", row.lastError.String)
	}
	if !row.registeredAtSet || !row.onboardedAtSet {
		t.Fatalf("timestamps registered=%t onboarded=%t; want both set", row.registeredAtSet, row.onboardedAtSet)
	}
	if row.productionUsername != prodCert || row.complianceCert != compCert {
		t.Fatalf("credentials not persisted: prod=%q comp=%q", row.productionUsername, row.complianceCert)
	}
	decProd, err := key.Decrypt(row.productionPassword)
	if err != nil || decProd != prodSecret {
		t.Fatalf("decrypted production secret = %q (err=%v); want %q", decProd, err, prodSecret)
	}
	decComp, err := key.Decrypt(row.complianceSecret)
	if err != nil || decComp != compSecret {
		t.Fatalf("decrypted compliance secret = %q (err=%v); want %q", decComp, err, compSecret)
	}
}

func TestOnboardBranchIntermediateStateWriteFailureDoesNotAbortIssuedCSID(t *testing.T) {
	row := validOnboardBranchRow()
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
	fake.failOnState[OnboardStateInvoices] = errors.New("transient lock wait timeout")
	key := onboardTestKey(t)

	stubOnboardSeams(
		t,
		func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
			return &sdk.CSRResult{CSR: "csr", PrivateKey: "priv"}, nil
		},
		func(_ context.Context, _ *zatca.Service, _, _ string, onStep func(string)) (*zatca.OnboardResult, error) {
			onStep(zatca.OnboardStepCompliance)
			onStep(zatca.OnboardStepInvoices)
			return &zatca.OnboardResult{
				ComplianceCert:      "comp-cert",
				ComplianceSecret:    "comp-secret",
				ComplianceRequestID: "1001",
				ProductionCert:      "prod-cert",
				ProductionSecret:    "prod-secret",
				ProductionRequestID: "2002",
			}, nil
		},
	)

	if err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, "123456", key); err != nil {
		t.Fatalf("OnboardBranchContext() aborted on intermediate state write failure: %v", err)
	}
	if row.zatcaStatus != ZATCAStatusActive || row.onboardState != OnboardStateDone || !row.onboardedAtSet {
		t.Fatalf("final row = status=%d state=%q onboarded=%t; want active/done", row.zatcaStatus, row.onboardState, row.onboardedAtSet)
	}
}

func TestOnboardBranchWrongOTPFailureAndSecretScrubbing(t *testing.T) {
	t.Setenv("ZATCA_ENC_KEY", "env-enc-secret-value-9988")

	row := validOnboardBranchRow()
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
	key := onboardTestKey(t)

	const (
		wrongOTP       = "849201"
		privKeyBody    = "MHQCAQEEISuperPrivateKeySecretBody1234567890"
		privKeyPEM     = "-----BEGIN EC PRIVATE KEY-----\n" + privKeyBody + "\n-----END EC PRIVATE KEY-----"
		compSecretLeak = "csid-comp-secret-776655"
		dsnLeak        = "zatca_user:SuperSecretDBPass99@tcp(10.0.0.5:3306)/tenant_acme"
	)

	stubOnboardSeams(
		t,
		func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
			return &sdk.CSRResult{CSR: "fake-csr", PrivateKey: privKeyPEM}, nil
		},
		func(_ context.Context, svc *zatca.Service, _, _ string, onStep func(string)) (*zatca.OnboardResult, error) {
			onStep(zatca.OnboardStepCompliance)
			svc.Config.CompliancePassword = compSecretLeak
			return nil, fmt.Errorf(
				`step 2 (compliance CSID): ZATCA API error (HTTP 400): {"code":"Invalid-OTP","message":"OTP %s rejected"} key=%s rawkey=%s comp=%s dsn=%s env=env-enc-secret-value-9988`,
				wrongOTP, privKeyPEM, privKeyBody, compSecretLeak, dsnLeak,
			)
		},
	)

	err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, wrongOTP, key)
	if err == nil {
		t.Fatal("OnboardBranchContext() succeeded on wrong OTP; want error")
	}

	gotStates := make([]string, 0, len(fake.history))
	for _, rec := range fake.history {
		gotStates = append(gotStates, rec.onboardState)
	}
	wantStates := []string{OnboardStateCSR, OnboardStateCompliance, OnboardStateFailed}
	if !reflect.DeepEqual(gotStates, wantStates) {
		t.Fatalf("onboard_state transitions = %v; want %v", gotStates, wantStates)
	}

	if row.zatcaStatus != ZATCAStatusNotActive {
		t.Fatalf("zatca_status = %d; want %d (unchanged on failure)", row.zatcaStatus, ZATCAStatusNotActive)
	}
	if row.onboardState != OnboardStateFailed {
		t.Fatalf("onboard_state = %q; want %q", row.onboardState, OnboardStateFailed)
	}
	if row.onboardedAtSet {
		t.Fatal("zatca_onboarded_at should not be set on failure")
	}
	if !row.lastError.Valid || row.lastError.String == "" {
		t.Fatalf("last_error was not persisted on failure: %+v", row.lastError)
	}
	if len(row.lastError.String) > maxOnboardErrorBytes {
		t.Fatalf("last_error len = %d; want <= %d", len(row.lastError.String), maxOnboardErrorBytes)
	}
	if !strings.Contains(row.lastError.String, "Invalid-OTP") {
		t.Fatalf("last_error = %q; want user-visible ZATCA reason preserved", row.lastError.String)
	}
	for _, forbidden := range []string{
		wrongOTP,
		privKeyBody,
		"BEGIN EC PRIVATE KEY",
		compSecretLeak,
		"SuperSecretDBPass99",
		"env-enc-secret-value-9988",
	} {
		if strings.Contains(row.lastError.String, forbidden) {
			t.Errorf("persisted last_error leaked secret %q: %s", forbidden, row.lastError.String)
		}
	}
}

func TestOnboardBranchValidationFailurePersistsError(t *testing.T) {
	row := validOnboardBranchRow()
	row.companyNameAR = ""
	row.onboardState = OnboardStateFailed
	row.lastError = sql.NullString{String: "stale previous error", Valid: true}

	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
	key := onboardTestKey(t)

	err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, "654321", key)
	if err == nil {
		t.Fatal("expected validation error for missing CompanyNameAR")
	}

	if len(fake.history) != 2 {
		t.Fatalf("history len = %d (%+v); want [csr, failed]", len(fake.history), fake.history)
	}
	if fake.history[0].onboardState != OnboardStateCSR || fake.history[0].lastError.Valid {
		t.Fatalf("first write = %+v; want csr with last_error=NULL", fake.history[0])
	}
	if fake.history[1].onboardState != OnboardStateFailed || !fake.history[1].lastError.Valid {
		t.Fatalf("second write = %+v; want failed with non-null last_error", fake.history[1])
	}
	if !strings.Contains(row.lastError.String, "CompanyNameAR") {
		t.Fatalf("last_error = %q; want mention of CompanyNameAR", row.lastError.String)
	}
	if row.zatcaStatus != ZATCAStatusNotActive {
		t.Fatalf("zatca_status = %d; want %d", row.zatcaStatus, ZATCAStatusNotActive)
	}
}

func TestOnboardBranchRefusesAlreadyOnboardedWithoutDowngrade(t *testing.T) {
	key := onboardTestKey(t)
	encLivePrivKey, err := key.Encrypt("live-production-private-key")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	cases := []struct {
		name               string
		complianceCert     string
		productionUsername string
		zatcaStatus        int
		onboardState       string
	}{
		{
			name:               "compliance certificate present",
			complianceCert:     "existing-compliance-cert",
			productionUsername: "existing-prod-cert",
			zatcaStatus:        ZATCAStatusActive,
			onboardState:       OnboardStateDone,
		},
		{
			name:               "legacy active zatca_status=1 without compliance cert",
			complianceCert:     "",
			productionUsername: "",
			zatcaStatus:        ZATCAStatusActive,
			onboardState:       OnboardStateNotStarted,
		},
		{
			name:               "legacy production username without compliance cert",
			complianceCert:     "",
			productionUsername: "legacy-prod-cert",
			zatcaStatus:        ZATCAStatusNotActive,
			onboardState:       OnboardStateNotStarted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := validOnboardBranchRow()
			row.complianceCert = tc.complianceCert
			row.productionUsername = tc.productionUsername
			row.zatcaStatus = tc.zatcaStatus
			row.onboardState = tc.onboardState
			row.privateKey = encLivePrivKey
			row.lastError = sql.NullString{}
			row.registeredAtSet = true
			row.onboardedAtSet = true

			db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})

			err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, "123456", key)
			if err == nil {
				t.Fatal("expected error for already-onboarded branch")
			}
			if !errors.Is(err, ErrAlreadyOnboarded) {
				t.Fatalf("err = %v; want ErrAlreadyOnboarded", err)
			}
			if len(fake.execQueries) != 0 {
				t.Fatalf("already-onboarded branch performed %d DB writes (%v); want 0", len(fake.execQueries), fake.execQueries)
			}
			if row.privateKey != encLivePrivKey {
				t.Fatal("zatca_private_key was overwritten on already-onboarded branch")
			}
			if row.zatcaStatus != tc.zatcaStatus {
				t.Fatalf("zatca_status changed to %d; want %d", row.zatcaStatus, tc.zatcaStatus)
			}
			if row.onboardState != tc.onboardState {
				t.Fatalf("onboard_state overwritten to %q; want %q", row.onboardState, tc.onboardState)
			}
			if row.lastError.Valid {
				t.Fatalf("last_error set to %q; want SQL NULL", row.lastError.String)
			}
		})
	}
}

func TestOnboardBranchRetryAfterFailureClearsStaleErrorAndCompletes(t *testing.T) {
	row := validOnboardBranchRow()
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
	key := onboardTestKey(t)

	const (
		badOTP  = "111222"
		goodOTP = "999888"
	)

	// Attempt 1: bad OTP fails at compliance CSID.
	stubOnboardSeams(
		t,
		func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
			return &sdk.CSRResult{CSR: "csr-attempt-1", PrivateKey: "priv-attempt-1"}, nil
		},
		func(_ context.Context, _ *zatca.Service, _, _ string, onStep func(string)) (*zatca.OnboardResult, error) {
			onStep(zatca.OnboardStepCompliance)
			return nil, errors.New(`step 2 (compliance CSID): ZATCA API error (HTTP 400): {"code":"Invalid-OTP","message":"Invalid OTP"}`)
		},
	)
	if err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, badOTP, key); err == nil {
		t.Fatal("attempt 1 succeeded with wrong OTP; want error")
	}
	if row.onboardState != OnboardStateFailed || !row.lastError.Valid || row.zatcaStatus != ZATCAStatusNotActive {
		t.Fatalf("after attempt 1: state=%q last_error=%+v status=%d", row.onboardState, row.lastError, row.zatcaStatus)
	}

	attempt2Start := len(fake.history)

	// Attempt 2: valid OTP clears stale last_error immediately on start (csr) and completes to done/active.
	stubOnboardSeams(
		t,
		func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
			return &sdk.CSRResult{CSR: "csr-attempt-2", PrivateKey: "priv-attempt-2"}, nil
		},
		func(_ context.Context, _ *zatca.Service, _, _ string, onStep func(string)) (*zatca.OnboardResult, error) {
			onStep(zatca.OnboardStepCompliance)
			onStep(zatca.OnboardStepInvoices)
			return &zatca.OnboardResult{
				ComplianceCert:      "comp-cert-2",
				ComplianceSecret:    "comp-secret-2",
				ComplianceRequestID: "3001",
				ProductionCert:      "prod-cert-2",
				ProductionSecret:    "prod-secret-2",
				ProductionRequestID: "4001",
			}, nil
		},
	)
	if err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, goodOTP, key); err != nil {
		t.Fatalf("attempt 2 error = %v", err)
	}

	retryHistory := fake.history[attempt2Start:]
	wantRetryStates := []string{
		OnboardStateCSR,
		OnboardStateCompliance,
		OnboardStateInvoices,
		OnboardStateDone,
	}
	gotRetryStates := make([]string, 0, len(retryHistory))
	for _, rec := range retryHistory {
		gotRetryStates = append(gotRetryStates, rec.onboardState)
		if rec.lastError.Valid {
			t.Errorf("retry step %s (%s) retained stale last_error = %q; want SQL NULL", rec.op, rec.onboardState, rec.lastError.String)
		}
	}
	if !reflect.DeepEqual(gotRetryStates, wantRetryStates) {
		t.Fatalf("retry transitions = %v; want %v", gotRetryStates, wantRetryStates)
	}
	if row.zatcaStatus != ZATCAStatusActive || row.onboardState != OnboardStateDone || row.lastError.Valid || !row.onboardedAtSet {
		t.Fatalf("final row after retry = status=%d state=%q last_error=%+v onboarded=%t",
			row.zatcaStatus, row.onboardState, row.lastError, row.onboardedAtSet)
	}
}

func TestOnboardBranchNotFoundDoesNotWriteConfig(t *testing.T) {
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{})
	key := onboardTestKey(t)

	err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 99, "123456", key)
	if err == nil {
		t.Fatal("expected error for missing branch")
	}
	if len(fake.execQueries) != 0 {
		t.Fatalf("missing branch triggered %d DB writes; want 0", len(fake.execQueries))
	}
}

func TestSanitizeOnboardErrorBoundsAndScrubsUTF8(t *testing.T) {
	// Long Arabic error message exceeding 1000 bytes + embedded OTP.
	longArabic := "خطأ في التحقق من الفاتورة " + strings.Repeat("ع", 700) + " otp=778899"
	got := sanitizeOnboardError(errors.New(longArabic), "778899")
	if len(got) > maxOnboardErrorBytes {
		t.Fatalf("len(got) = %d; want <= %d", len(got), maxOnboardErrorBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated error is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected truncated error to end with ellipsis, got suffix %q", got[len(got)-10:])
	}
	if strings.Contains(got, "778899") {
		t.Fatalf("sanitized error leaked OTP: %q", got)
	}
}

func TestMarkOnboardStartedContext(t *testing.T) {
	t.Run("clears stale failed state and last_error on non-onboarded branch", func(t *testing.T) {
		row := validOnboardBranchRow()
		row.onboardState = OnboardStateFailed
		row.lastError = sql.NullString{String: "stale invalid OTP error", Valid: true}
		row.zatcaStatus = ZATCAStatusNotActive
		row.complianceCert = ""

		db, _ := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
		if err := MarkOnboardStartedContext(context.Background(), db, 7); err != nil {
			t.Fatalf("MarkOnboardStartedContext() error = %v", err)
		}
		if row.onboardState != OnboardStateCSR {
			t.Fatalf("onboard_state = %q; want %q", row.onboardState, OnboardStateCSR)
		}
		if row.lastError.Valid {
			t.Fatalf("last_error = %q; want SQL NULL", row.lastError.String)
		}
		if row.zatcaStatus != ZATCAStatusNotActive {
			t.Fatalf("zatca_status = %d; want %d", row.zatcaStatus, ZATCAStatusNotActive)
		}
	})

	t.Run("skips row with existing compliance certificate", func(t *testing.T) {
		row := validOnboardBranchRow()
		row.zatcaStatus = ZATCAStatusNotActive
		row.complianceCert = "already-issued-compliance-cert"
		row.onboardState = OnboardStateDone
		row.lastError = sql.NullString{String: "keep-untouched", Valid: true}

		db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
		if err := MarkOnboardStartedContext(context.Background(), db, 7); err != nil {
			t.Fatalf("MarkOnboardStartedContext() error = %v", err)
		}
		if len(fake.history) != 0 {
			t.Fatalf("expected 0 row mutations, got %+v", fake.history)
		}
		if row.onboardState != OnboardStateDone || row.lastError.String != "keep-untouched" {
			t.Fatalf("row was modified: state=%q last_error=%+v", row.onboardState, row.lastError)
		}
	})

	t.Run("skips legacy active row with zatca_status=1", func(t *testing.T) {
		row := validOnboardBranchRow()
		row.zatcaStatus = ZATCAStatusActive
		row.complianceCert = ""
		row.onboardState = OnboardStateDone
		row.lastError = sql.NullString{}

		db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
		if err := MarkOnboardStartedContext(context.Background(), db, 7); err != nil {
			t.Fatalf("MarkOnboardStartedContext() error = %v", err)
		}
		if len(fake.history) != 0 {
			t.Fatalf("expected 0 row mutations, got %+v", fake.history)
		}
		if row.zatcaStatus != ZATCAStatusActive || row.onboardState != OnboardStateDone {
			t.Fatalf("active row was modified: status=%d state=%q", row.zatcaStatus, row.onboardState)
		}
	})

	t.Run("skips legacy row with production username and empty compliance cert", func(t *testing.T) {
		row := validOnboardBranchRow()
		row.zatcaStatus = ZATCAStatusNotActive
		row.complianceCert = ""
		row.productionUsername = "legacy-prod-cert"
		row.onboardState = OnboardStateNotStarted
		row.lastError = sql.NullString{String: "keep-untouched", Valid: true}

		db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
		if err := MarkOnboardStartedContext(context.Background(), db, 7); err != nil {
			t.Fatalf("MarkOnboardStartedContext() error = %v", err)
		}
		if len(fake.history) != 0 {
			t.Fatalf("expected 0 row mutations, got %+v", fake.history)
		}
		if row.onboardState != OnboardStateNotStarted || row.lastError.String != "keep-untouched" {
			t.Fatalf("production row was modified: state=%q last_error=%+v", row.onboardState, row.lastError)
		}
	})

	t.Run("no-ops cleanly when config row does not exist yet or db is nil", func(t *testing.T) {
		if err := MarkOnboardStartedContext(context.Background(), nil, 7); err != nil {
			t.Fatalf("nil db error = %v; want nil", err)
		}
		row := validOnboardBranchRow()
		row.hasConfig = false
		db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})
		if err := MarkOnboardStartedContext(context.Background(), db, 7); err != nil {
			t.Fatalf("missing config row error = %v; want nil", err)
		}
		if row.hasConfig || len(fake.history) != 0 {
			t.Fatalf("unexpected row creation on UPDATE: hasConfig=%t history=%+v", row.hasConfig, fake.history)
		}

		// Subsequent full onboarding upserts the missing branch_zatca_config row cleanly.
		key := onboardTestKey(t)
		stubOnboardSeams(
			t,
			func(_ *zatca.Service, _ config.CSRConfig) (*sdk.CSRResult, error) {
				return &sdk.CSRResult{CSR: "csr-new", PrivateKey: "priv-new"}, nil
			},
			func(_ context.Context, _ *zatca.Service, _, _ string, onStep func(string)) (*zatca.OnboardResult, error) {
				onStep(zatca.OnboardStepCompliance)
				onStep(zatca.OnboardStepInvoices)
				return &zatca.OnboardResult{
					ComplianceCert:      "comp-cert",
					ComplianceSecret:    "comp-secret",
					ComplianceRequestID: "1",
					ProductionCert:      "prod-cert",
					ProductionSecret:    "prod-secret",
					ProductionRequestID: "2",
				}, nil
			},
		)
		if err := OnboardBranchContext(context.Background(), db, &config.Config{Env: config.Sandbox}, 7, "123456", key); err != nil {
			t.Fatalf("OnboardBranchContext() on brand-new branch without config row failed: %v", err)
		}
		if !row.hasConfig || row.zatcaStatus != ZATCAStatusActive || row.onboardState != OnboardStateDone {
			t.Fatalf("row after brand-new onboard = hasConfig=%t status=%d state=%q", row.hasConfig, row.zatcaStatus, row.onboardState)
		}
	})
}

func TestPersistOnboardFailureSurvivesCancelledContext(t *testing.T) {
	row := validOnboardBranchRow()
	db, fake := newOnboardFakeDB(t, map[int64]*onboardBranchFixtureRow{7: row})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	persistOnboardFailure(canceledCtx, db, 7, fmt.Errorf("request aborted for otp=554433: %w", context.Canceled), "554433")

	if !fake.lastExecHasDead {
		t.Fatal("persistOnboardFailure did not pass a bounded timeout context")
	}
	if row.onboardState != OnboardStateFailed {
		t.Fatalf("onboard_state = %q; want %q even with cancelled caller context", row.onboardState, OnboardStateFailed)
	}
	if !row.lastError.Valid || !strings.Contains(row.lastError.String, "context canceled") {
		t.Fatalf("last_error = %+v; want persisted sanitized error", row.lastError)
	}
	if strings.Contains(row.lastError.String, "554433") {
		t.Fatalf("last_error leaked OTP: %q", row.lastError.String)
	}
	if row.zatcaStatus != ZATCAStatusNotActive {
		t.Fatalf("zatca_status = %d; want %d", row.zatcaStatus, ZATCAStatusNotActive)
	}

	// Also verify nil context does not panic.
	persistOnboardFailure(nil, db, 7, errors.New("nil context failure"))
	if !strings.Contains(row.lastError.String, "nil context failure") {
		t.Fatalf("last_error after nil ctx = %+v; want persisted error", row.lastError)
	}
}
