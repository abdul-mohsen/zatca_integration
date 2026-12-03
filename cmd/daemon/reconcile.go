package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/processor"
	"github.com/zatca-go/zatca/queue"
	"github.com/zatca-go/zatca/secutil"
	"github.com/zatca-go/zatca/storeconfig"
	"github.com/zatca-go/zatca/tenant"
	"github.com/zatca-go/zatca/zatca"
)

type branchEntry struct {
	svc *zatca.Service
	cfg *config.Config
}

type workerHandle struct {
	cancel context.CancelFunc
	done   <-chan struct{}
}

type tenantReconcileStatus struct {
	tenant                  tenant.Tenant
	startupErr              error
	branchDiscoveryComplete bool
	branchDiscoveryErr      error
}

type tenantReadinessReport struct {
	Tenant           string  `json:"tenant"`
	Database         string  `json:"database"`
	Status           string  `json:"status"`
	Ready            bool    `json:"ready"`
	BranchDiscovery  string  `json:"branch_discovery"`
	ExpectedBranches []int64 `json:"expected_branches"`
	ActiveWorkers    int     `json:"active_workers"`
	Error            string  `json:"error,omitempty"`
}

type daemonReadinessReport struct {
	Status        string                  `json:"status"`
	Ready         bool                    `json:"ready"`
	GlobalError   string                  `json:"global_error,omitempty"`
	ActiveWorkers int                     `json:"active_workers"`
	Tenants       []tenantReadinessReport `json:"tenants"`
	Error         string                  `json:"error,omitempty"`
}

// daemonReconciler owns the live tenant and branch topology. The master
// registry is the only discovery source; NATS messages never create tenants.
type daemonReconciler struct {
	ctx              context.Context
	cancel           context.CancelFunc
	masterDB         *sql.DB
	baseDSN          string
	adminDSN         string
	encKey           *secutil.Key
	nc               *nats.Conn
	js               nats.JetStreamContext
	wg               *sync.WaitGroup
	ackWait          time.Duration
	maxDeliver       int
	providerFactory  processor.ProviderFactory
	providerEndpoint string
	tenantDBPrefix   string

	reconcileMu     sync.Mutex
	mu              sync.RWMutex
	tenants         map[string]*tenantCtx
	workers         map[string]workerHandle
	subs            map[string]*nats.Subscription
	caches          map[string]map[int64]*branchEntry
	registry        *tenant.Registry
	tenantReadiness map[string]tenantReconcileStatus

	lastReconcileAt        time.Time
	lastGlobalReconcileErr error
}

func newDaemonReconciler(
	ctx context.Context,
	masterDB *sql.DB,
	baseDSN, adminDSN string,
	encKey *secutil.Key,
	nc *nats.Conn,
	js nats.JetStreamContext,
	wg *sync.WaitGroup,
	ackWait time.Duration,
	maxDeliver int,
) *daemonReconciler {
	childCtx, cancel := context.WithCancel(ctx)
	return &daemonReconciler{
		ctx:             childCtx,
		cancel:          cancel,
		masterDB:        masterDB,
		baseDSN:         baseDSN,
		adminDSN:        adminDSN,
		encKey:          encKey,
		nc:              nc,
		js:              js,
		wg:              wg,
		ackWait:         ackWait,
		maxDeliver:      maxDeliver,
		tenants:         make(map[string]*tenantCtx),
		workers:         make(map[string]workerHandle),
		subs:            make(map[string]*nats.Subscription),
		caches:          make(map[string]map[int64]*branchEntry),
		registry:        tenant.NewRegistry(),
		tenantReadiness: make(map[string]tenantReconcileStatus),
	}
}

func newDaemonReconcilerWithProviderFactory(
	ctx context.Context,
	masterDB *sql.DB,
	baseDSN, adminDSN string,
	encKey *secutil.Key,
	nc *nats.Conn,
	js nats.JetStreamContext,
	wg *sync.WaitGroup,
	ackWait time.Duration,
	maxDeliver int,
	providerFactory processor.ProviderFactory,
) *daemonReconciler {
	r := newDaemonReconciler(ctx, masterDB, baseDSN, adminDSN, encKey, nc, js, wg, ackWait, maxDeliver)
	r.providerFactory = providerFactory
	return r
}

func (r *daemonReconciler) getService(dbName string, branchID int64) (*zatca.Service, *config.Config, error) {
	r.mu.RLock()
	tc, ok := r.tenants[dbName]
	if ok {
		if cache, exists := r.caches[dbName]; exists {
			if entry, exists := cache[branchID]; exists {
				r.mu.RUnlock()
				return entry.svc, entry.cfg, nil
			}
		}
	}
	r.mu.RUnlock()
	if !ok {
		return nil, nil, fmt.Errorf("unknown tenant db: %s", dbName)
	}

	bz, err := storeconfig.LoadBranchZATCA(tc.db, branchID, r.encKey)
	if err != nil {
		return nil, nil, fmt.Errorf("load branch %d ZATCA config: %w", branchID, err)
	}
	if !bz.IsRegistered() {
		return nil, nil, fmt.Errorf("branch %d not registered with ZATCA", branchID)
	}
	branchCfg := bz.ToConfig(tc.cfg)
	svc := bz.NewService(tc.cfg)

	r.mu.Lock()
	if r.caches[dbName] == nil {
		r.caches[dbName] = make(map[int64]*branchEntry)
	}
	r.caches[dbName][branchID] = &branchEntry{svc: svc, cfg: branchCfg}
	r.mu.Unlock()
	return svc, branchCfg, nil
}

func (r *daemonReconciler) reconcile(ctx context.Context) error {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()
	var globalReconcileErr error
	defer func() {
		r.mu.Lock()
		r.lastReconcileAt = time.Now()
		r.lastGlobalReconcileErr = globalReconcileErr
		r.mu.Unlock()
	}()

	discovered, err := tenant.LoadAllWithPrefixContext(ctx, r.masterDB, r.tenantDBPrefix)
	if err != nil {
		globalReconcileErr = fmt.Errorf("load tenant registry: %w", err)
		return err
	}
	if _, err := r.registry.Reconcile(discovered); err != nil {
		globalReconcileErr = fmt.Errorf("reconcile tenant registry: %w", err)
		return err
	}

	desired := make(map[string]tenant.Tenant, len(discovered))
	for _, current := range discovered {
		desired[current.DBName] = current
	}

	r.mu.RLock()
	current := make(map[string]*tenantCtx, len(r.tenants))
	for dbName, tc := range r.tenants {
		current[dbName] = tc
	}
	r.mu.RUnlock()

	for dbName, tc := range current {
		target, exists := desired[dbName]
		if !exists || target.TenantKey != tc.tenant.TenantKey {
			r.removeTenant(dbName)
			continue
		}
		if tc.tenant != target {
			r.removeTenant(dbName)
		}
	}

	r.syncTenantReadiness(discovered)

	var failures []error
	for _, target := range discovered {
		r.mu.RLock()
		_, exists := r.tenants[target.DBName]
		r.mu.RUnlock()
		if !exists {
			if err := r.addTenant(target); err != nil {
				r.recordTenantStartupError(target, err)
				failures = append(failures, fmt.Errorf("tenant %s (%s) failed to start: %w", target.Name, target.DBName, err))
			} else {
				r.recordTenantStartupError(target, nil)
			}
		}
	}

	r.mu.RLock()
	tenants := make([]*tenantCtx, 0, len(r.tenants))
	for _, tc := range r.tenants {
		tenants = append(tenants, tc)
	}
	r.mu.RUnlock()
	for _, tc := range tenants {
		if err := r.reconcileBranches(ctx, tc); err != nil {
			failures = append(failures, fmt.Errorf("tenant %s (%s) branch reconciliation failed: %w",
				tc.tenant.Name, tc.tenant.DBName, err))
		}
	}
	return errors.Join(failures...)
}

func (r *daemonReconciler) syncTenantReadiness(discovered []tenant.Tenant) {
	desired := make(map[string]tenant.Tenant, len(discovered))
	for _, current := range discovered {
		desired[current.DBName] = current
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for dbName, status := range r.tenantReadiness {
		target, exists := desired[dbName]
		if !exists || status.tenant.TenantKey != target.TenantKey {
			delete(r.tenantReadiness, dbName)
		}
	}
	for dbName, target := range desired {
		status, exists := r.tenantReadiness[dbName]
		if !exists {
			status = tenantReconcileStatus{tenant: target}
		} else {
			status.tenant = target
		}
		r.tenantReadiness[dbName] = status
	}
}

func (r *daemonReconciler) recordTenantStartupError(t tenant.Tenant, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	status := r.tenantReadiness[t.DBName]
	status.tenant = t
	status.startupErr = err
	if err != nil {
		status.branchDiscoveryComplete = false
		status.branchDiscoveryErr = nil
	}
	r.tenantReadiness[t.DBName] = status
}

func (r *daemonReconciler) recordBranchDiscovery(t tenant.Tenant, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	status := r.tenantReadiness[t.DBName]
	status.tenant = t
	status.startupErr = nil
	status.branchDiscoveryComplete = err == nil
	status.branchDiscoveryErr = err
	r.tenantReadiness[t.DBName] = status
}

func (r *daemonReconciler) addTenant(t tenant.Tenant) error {
	if t.ZATCAEnv != "" {
		if _, err := config.ParseEnv(t.ZATCAEnv); err != nil {
			return fmt.Errorf("invalid ZATCA environment: %w", err)
		}
	}
	tdb, err := tenant.OpenDB(t, r.baseDSN)
	if err != nil {
		return err
	}
	chain := queue.NewSQLChain(tdb)
	if err := chain.Preflight(r.ctx); err != nil {
		tdb.Close()
		return err
	}
	env := config.Sandbox
	if t.ZATCAEnv != "" {
		env, _ = config.ParseEnv(t.ZATCAEnv)
	}
	tc := &tenantCtx{
		tenant:           t,
		db:               tdb,
		cfg:              &config.Config{Env: env, ProviderEndpoint: r.providerEndpoint},
		encKey:           r.encKey,
		claims:           queue.NewSQLClaimStore(tdb),
		chain:            chain,
		providerFactory:  r.providerFactory,
		ackWait:          r.ackWait,
		maxDeliver:       r.maxDeliver,
		startBranch:      r.startBranch,
		expectedBranches: make(map[int64]struct{}),
	}
	if r.adminDSN != "" {
		if adminDB, adminErr := tenant.OpenDB(t, r.adminDSN); adminErr != nil {
			slog.Warn("admin DB for tenant failed; onboarding uses runtime user",
				"step", "reconcile_tenant",
				"status", "degraded",
				"tenant_id", t.TenantKey,
				"db_name", t.DBName,
				"error", observability.ScrubErrorString(adminErr),
			)
		} else {
			tc.adminDB = adminDB
		}
	}

	r.mu.Lock()
	r.tenants[t.DBName] = tc
	r.caches[t.DBName] = make(map[int64]*branchEntry)
	observability.SetActiveTenantWorkers(len(r.tenants))
	r.mu.Unlock()

	onboardSub, err := subscribeOnboardResponder(r.nc, r.js, tc, r.getService, r.wg)
	if err != nil {
		r.removeTenant(t.DBName)
		return fmt.Errorf("subscribe onboarding for %s: %w", t.DBName, err)
	}
	reconcileSub, err := subscribeReconcileResponder(r.nc, tc, r.handleReconcileRequest)
	if err != nil {
		_ = onboardSub.Unsubscribe()
		r.removeTenant(t.DBName)
		return fmt.Errorf("subscribe reconciliation for %s: %w", t.DBName, err)
	}
	r.mu.Lock()
	r.subs["onboard:"+t.DBName] = onboardSub
	r.subs["reconcile:"+t.TenantKey] = reconcileSub
	r.mu.Unlock()
	slog.Info("tenant ready",
		"step", "reconcile_tenant",
		"status", "ready",
		"tenant_id", t.TenantKey,
		"db_name", t.DBName,
	)
	return nil
}

func (r *daemonReconciler) removeTenant(dbName string) {
	r.mu.Lock()
	tc := r.tenants[dbName]
	if tc != nil {
		tc.onboardingStateMu.Lock()
		tc.onboardingStopping = true
		tc.onboardingStateMu.Unlock()
	}
	delete(r.tenants, dbName)
	delete(r.caches, dbName)
	delete(r.tenantReadiness, dbName)
	observability.SetActiveTenantWorkers(len(r.tenants))
	var workers []workerHandle
	prefix := dbName + ":"
	for key, worker := range r.workers {
		if strings.HasPrefix(key, prefix) {
			workers = append(workers, worker)
			delete(r.workers, key)
			unmarkBranchActive(dbName, branchIDFromKey(key))
		}
	}
	var subscriptions []*nats.Subscription
	if tc != nil {
		for key, sub := range r.subs {
			if key == "onboard:"+dbName || key == "reconcile:"+tc.tenant.TenantKey {
				subscriptions = append(subscriptions, sub)
				delete(r.subs, key)
			}
		}
	}
	r.mu.Unlock()
	for _, worker := range workers {
		worker.cancel()
	}
	for _, sub := range subscriptions {
		_ = sub.Unsubscribe()
	}
	if tc != nil {
		tc.onboardingWG.Wait()
	}
	for _, worker := range workers {
		<-worker.done
	}
	if tc != nil {
		_ = tc.db.Close()
		if tc.adminDB != nil {
			_ = tc.adminDB.Close()
		}
		slog.Info("tenant removed from reconciliation",
			"step", "reconcile_tenant",
			"status", "removed",
			"tenant_id", tc.tenant.TenantKey,
			"db_name", dbName,
		)
	}
}

func (r *daemonReconciler) reconcileBranches(ctx context.Context, tc *tenantCtx) error {
	branches, err := processor.QueryActiveBranchesContext(ctx, tc.db)
	if err != nil {
		r.recordBranchDiscovery(tc.tenant, err)
		return fmt.Errorf("query active branches: %w", err)
	}
	active := make(map[int64]bool, len(branches))
	for _, branchID := range branches {
		active[branchID] = true
		r.startBranch(tc, tc.tenant.DBName, branchID)
	}
	tc.expectedBranchesMu.Lock()
	tc.expectedBranches = make(map[int64]struct{}, len(branches))
	for _, branchID := range branches {
		tc.expectedBranches[branchID] = struct{}{}
	}
	tc.expectedBranchesMu.Unlock()
	var stopped []workerHandle
	r.mu.Lock()
	delete(r.caches, tc.tenant.DBName)
	for key, worker := range r.workers {
		if !strings.HasPrefix(key, tc.tenant.DBName+":") {
			continue
		}
		branchID := branchIDFromKey(key)
		if !active[branchID] {
			stopped = append(stopped, worker)
			delete(r.workers, key)
			unmarkBranchActive(tc.tenant.DBName, branchID)
		}
	}
	r.mu.Unlock()
	for _, worker := range stopped {
		worker.cancel()
	}
	for _, worker := range stopped {
		<-worker.done
	}
	if len(branches) == 0 {
		slog.Info("no active branches for tenant",
			"step", "reconcile_branches",
			"status", "empty",
			"tenant_id", tc.tenant.TenantKey,
			"db_name", tc.tenant.DBName,
		)
	}
	r.recordBranchDiscovery(tc.tenant, nil)
	return nil
}

func (r *daemonReconciler) startBranch(tc *tenantCtx, dbName string, branchID int64) {
	key := branchKey(dbName, branchID)
	r.mu.Lock()
	if current, exists := r.tenants[dbName]; !exists || current != tc {
		r.mu.Unlock()
		return
	}
	if _, exists := r.workers[key]; exists {
		r.mu.Unlock()
		return
	}
	workerCtx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	r.workers[key] = workerHandle{cancel: cancel, done: done}
	r.mu.Unlock()
	setBranchActive(dbName, branchID)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		defer unmarkBranchActive(dbName, branchID)
		runWorkerContext(workerCtx, r.js, tc, r.getService, dbName, branchID)
	}()
}

func branchIDFromKey(key string) int64 {
	var branchID int64
	if _, err := fmt.Sscanf(key[strings.LastIndexByte(key, ':')+1:], "%d", &branchID); err != nil {
		return 0
	}
	return branchID
}

func (r *daemonReconciler) loop(interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			if err := r.reconcile(r.ctx); err != nil {
				slog.Warn("tenant reconciliation failed",
					"step", "reconcile",
					"status", "error",
					"error", observability.ScrubErrorString(err),
				)
			}
		}
	}
}

func (r *daemonReconciler) readinessReport(context.Context) daemonReadinessReport {
	r.mu.RLock()
	reconciledAt := r.lastReconcileAt
	globalReconcileErr := r.lastGlobalReconcileErr
	tenants := make(map[string]*tenantCtx, len(r.tenants))
	for dbName, tc := range r.tenants {
		tenants[dbName] = tc
	}
	tenantStatuses := make(map[string]tenantReconcileStatus, len(r.tenantReadiness))
	for dbName, status := range r.tenantReadiness {
		tenantStatuses[dbName] = status
	}
	workers := make(map[string]workerHandle, len(r.workers))
	for key, worker := range r.workers {
		workers[key] = worker
	}
	subs := make(map[string]*nats.Subscription, len(r.subs))
	for key, sub := range r.subs {
		subs[key] = sub
	}
	js := r.js
	r.mu.RUnlock()

	report := daemonReadinessReport{
		Status:  "healthy",
		Ready:   true,
		Tenants: make([]tenantReadinessReport, 0, len(tenantStatuses)+len(tenants)),
	}
	var readinessErrors []string
	if reconciledAt.IsZero() {
		report.Ready = false
		readinessErrors = append(readinessErrors, "tenant reconciliation has not completed")
	}
	if globalReconcileErr != nil {
		report.Ready = false
		report.GlobalError = globalReconcileErr.Error()
		readinessErrors = append(readinessErrors,
			fmt.Sprintf("global tenant discovery is unhealthy: %v", globalReconcileErr))
	}

	activeWorkers := 0
	activeWorkersByTenant := make(map[string]int, len(tenants))

	for key, worker := range workers {
		if workerStopped(worker.done) {
			continue
		}
		activeWorkers++
		if separator := strings.LastIndexByte(key, ':'); separator > 0 {
			activeWorkersByTenant[key[:separator]]++
		}
	}
	report.ActiveWorkers = activeWorkers
	if len(tenants) == 0 {
		report.Ready = false
		readinessErrors = append(readinessErrors, "daemon has no active tenants")
	}

	tenantNames := make([]string, 0, len(tenantStatuses)+len(tenants))
	seenTenants := make(map[string]struct{}, len(tenantStatuses)+len(tenants))
	for dbName := range tenantStatuses {
		tenantNames = append(tenantNames, dbName)
		seenTenants[dbName] = struct{}{}
	}
	for dbName := range tenants {
		if _, exists := seenTenants[dbName]; !exists {
			tenantNames = append(tenantNames, dbName)
		}
	}
	sort.Strings(tenantNames)

	degraded := false
	totalExpectedBranches := 0
	for _, dbName := range tenantNames {
		status, hasStatus := tenantStatuses[dbName]
		tc := tenants[dbName]
		if !hasStatus && tc != nil {
			status.tenant = tc.tenant
		}
		tenantReport := tenantReadinessReport{
			Tenant:           status.tenant.Name,
			Database:         dbName,
			Status:           "unhealthy",
			Ready:            false,
			BranchDiscovery:  "pending",
			ExpectedBranches: []int64{},
			ActiveWorkers:    activeWorkersByTenant[dbName],
		}
		if tenantReport.Tenant == "" {
			tenantReport.Tenant = dbName
		}
		switch {
		case status.startupErr != nil:
			tenantReport.Status = "degraded"
			tenantReport.Error = status.startupErr.Error()
			degraded = true
		case status.branchDiscoveryErr != nil:
			tenantReport.BranchDiscovery = "failed"
			tenantReport.Error = status.branchDiscoveryErr.Error()
			report.Ready = false
			readinessErrors = append(readinessErrors,
				fmt.Sprintf("branch discovery for tenant %s failed: %v", dbName, status.branchDiscoveryErr))
		case !status.branchDiscoveryComplete:
			tenantReport.Error = "branch discovery has not completed"
			report.Ready = false
			readinessErrors = append(readinessErrors,
				fmt.Sprintf("branch discovery for tenant %s has not completed", dbName))
		case tc == nil:
			tenantReport.BranchDiscovery = "complete"
			tenantReport.Error = "tenant context is not active"
			report.Ready = false
			readinessErrors = append(readinessErrors,
				fmt.Sprintf("tenant %s context is not active", dbName))
		default:
			tenantReport.BranchDiscovery = "complete"
			branches := tc.expectedBranchSnapshot()
			sort.Slice(branches, func(i, j int) bool { return branches[i] < branches[j] })
			tenantReport.ExpectedBranches = branches
			totalExpectedBranches += len(branches)
			var tenantErrors []string
			if sub := subs["onboard:"+dbName]; sub == nil || !sub.IsValid() {
				tenantErrors = append(tenantErrors, fmt.Sprintf("onboarding responder for tenant %s", dbName))
			}
			if sub := subs["reconcile:"+tc.tenant.TenantKey]; sub == nil || !sub.IsValid() {
				tenantErrors = append(tenantErrors, fmt.Sprintf("reconciliation responder for tenant %s", tc.tenant.TenantKey))
			}
			for _, branchID := range branches {
				key := branchKey(dbName, branchID)
				worker, exists := workers[key]
				if !exists || workerStopped(worker.done) {
					tenantErrors = append(tenantErrors, fmt.Sprintf("worker for %s branch %d", dbName, branchID))
					continue
				}
				if js == nil {
					tenantErrors = append(tenantErrors, fmt.Sprintf("JetStream consumer for %s branch %d", dbName, branchID))
					continue
				}
				if _, err := js.ConsumerInfo(queue.StreamName, queue.OrderedConsumerName(dbName, branchID)); err != nil {
					tenantErrors = append(tenantErrors,
						fmt.Sprintf("JetStream consumer for %s branch %d: %v", dbName, branchID, err))
				}
			}
			if len(tenantErrors) > 0 {
				tenantReport.Error = strings.Join(tenantErrors, "; ")
				report.Ready = false
				readinessErrors = append(readinessErrors, tenantReport.Error)
			} else {
				tenantReport.Status = "ready"
				tenantReport.Ready = true
			}
		}
		report.Tenants = append(report.Tenants, tenantReport)
	}
	if totalExpectedBranches > 0 && activeWorkers == 0 {
		report.Ready = false
		readinessErrors = append(readinessErrors, "daemon has no active tenant workers")
	}

	switch {
	case !report.Ready:
		report.Status = "unhealthy"
	case degraded:
		report.Status = "degraded"
	}
	if len(readinessErrors) > 0 {
		report.Error = strings.Join(readinessErrors, "; ")
	}
	return report
}

func (r *daemonReconciler) checkReadiness(ctx context.Context) error {
	report := r.readinessReport(ctx)
	if report.Ready {
		return nil
	}
	if report.Error == "" {
		return errors.New("daemon readiness is unhealthy")
	}
	return errors.New(report.Error)
}

func workerStopped(done <-chan struct{}) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (r *daemonReconciler) stop() {
	r.cancel()
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()

	r.mu.RLock()
	dbNames := make([]string, 0, len(r.tenants))
	for dbName := range r.tenants {
		dbNames = append(dbNames, dbName)
	}
	r.mu.RUnlock()
	for _, dbName := range dbNames {
		r.removeTenant(dbName)
	}
	r.wg.Wait()
}

func (r *daemonReconciler) handleReconcileRequest(ctx context.Context, tc *tenantCtx, req queue.ReconcileRequest) queue.ReconcileReply {
	if req.TenantKey != tc.tenant.TenantKey || req.DBName != tc.tenant.DBName {
		return queue.ReconcileReply{Error: "the request is for another tenant"}
	}
	stored, err := tc.chain.Stored(ctx, queue.Message{ID: req.BillID})
	if err != nil {
		return queue.ReconcileReply{Error: err.Error()}
	}
	if stored == nil {
		return queue.ReconcileReply{Error: fmt.Sprintf("bill %d has no committed invoice", req.BillID)}
	}
	if req.InvoiceUUID != "" && req.InvoiceUUID != stored.UUID {
		return queue.ReconcileReply{Error: "invoice UUID does not match the stored invoice"}
	}
	if req.InvoiceHash != "" && req.InvoiceHash != stored.Hash {
		return queue.ReconcileReply{Error: "invoice hash does not match the stored invoice"}
	}
	if req.Action == queue.ReconcileActionStatus {
		state := stored.Outcome
		if state == "" {
			state = "pending"
		}
		evidence := "recorded"
		if stored.OutcomeEvidence == queue.EvidenceExternal {
			evidence = "external"
		}
		return queue.ReconcileReply{
			Accepted:    true,
			State:       state,
			Evidence:    evidence,
			EvidenceID:  stored.EvidenceID,
			InvoiceHash: stored.Hash,
		}
	}
	if stored.Outcome != "" && stored.Outcome != queue.OutcomeAmbiguous {
		return queue.ReconcileReply{Error: "the invoice already has a final recorded outcome"}
	}
	if err := tc.chain.Record(ctx, *stored, queue.Outcome{
		State:        req.State,
		ProviderCode: req.ProviderCode,
		Message:      req.Message,
		Evidence:     queue.EvidenceExternal,
		EvidenceID:   req.EvidenceID,
	}); err != nil {
		return queue.ReconcileReply{Error: err.Error()}
	}
	return queue.ReconcileReply{
		Accepted:    true,
		State:       req.State,
		Evidence:    "external",
		EvidenceID:  req.EvidenceID,
		InvoiceHash: stored.Hash,
	}
}

func subscribeReconcileResponder(
	nc *nats.Conn,
	tc *tenantCtx,
	handle func(context.Context, *tenantCtx, queue.ReconcileRequest) queue.ReconcileReply,
) (*nats.Subscription, error) {
	return nc.QueueSubscribe(queue.ReconcileSubject(tc.tenant.TenantKey), "zatca-reconcilers", func(m *nats.Msg) {
		start := time.Now()
		reqCtx, natsMeta := observability.ExtractNATSContext(context.Background(), m.Header)
		tenantID := tc.tenant.TenantKey
		if tenantID == "" {
			tenantID = natsMeta.TenantID
		}
		reqCtx = observability.WithCorrelation(reqCtx, observability.Correlation{
			TenantID:  tenantID,
			DBName:    tc.tenant.DBName,
			RequestID: natsMeta.RequestID,
			UserID:    natsMeta.UserID,
		})
		spanAttrs := []attribute.KeyValue{
			attribute.String("tenant.id", tenantID),
			attribute.String("db.name", tc.tenant.DBName),
			attribute.String("messaging.system", "nats"),
			attribute.String("messaging.destination.name", m.Subject),
		}
		if natsMeta.RequestID != "" {
			spanAttrs = append(spanAttrs, attribute.String("request.id", natsMeta.RequestID))
		}
		if natsMeta.UserID != "" {
			spanAttrs = append(spanAttrs, attribute.String("enduser.id", natsMeta.UserID))
		}
		reqCtx, span := observability.Tracer().Start(
			reqCtx,
			"zatca.bill.reconcile",
			trace.WithSpanKind(trace.SpanKindConsumer),
			trace.WithAttributes(spanAttrs...),
		)
		defer span.End()

		req, err := queue.DecodeReconcileRequest(m.Data)
		if err == nil {
			reqCtx = observability.WithCorrelation(reqCtx, observability.Correlation{
				BranchID: req.BranchID,
				BillID:   req.BillID,
			})
			span.SetAttributes(
				attribute.Int64("branch.id", req.BranchID),
				attribute.Int64("erp.bill_id", req.BillID),
			)
			if req.TenantKey != tc.tenant.TenantKey {
				err = errors.New("the request subject and tenant key do not match")
			}
		}
		var reply queue.ReconcileReply
		if err != nil {
			scrubbed := observability.ScrubError(err)
			span.RecordError(scrubbed)
			span.SetStatus(codes.Error, scrubbed.Error())
			reply.Error = scrubbed.Error()
		} else {
			reply = handle(reqCtx, tc, req)
			if reply.Error != "" {
				reply.Error = observability.ScrubString(reply.Error)
				span.SetStatus(codes.Error, reply.Error)
			} else {
				span.SetStatus(codes.Ok, "")
			}
		}
		data, marshalErr := json.Marshal(reply)
		if marshalErr != nil {
			slog.ErrorContext(reqCtx, "failed to encode reconciliation reply",
				"step", "reconcile_reply",
				"status", "error",
				"duration_ms", time.Since(start).Milliseconds(),
				"error", observability.ScrubErrorString(marshalErr),
			)
			return
		}
		if err := m.Respond(data); err != nil {
			slog.ErrorContext(reqCtx, "failed to reply to reconciliation request",
				"step", "reconcile_reply",
				"status", "error",
				"duration_ms", time.Since(start).Milliseconds(),
				"error", observability.ScrubErrorString(err),
			)
		}
	})
}
