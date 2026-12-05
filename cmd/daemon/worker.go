package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/zatca-go/zatca/tenant"
	"github.com/zatca-go/zatca/zatca"
)

// tenantCtx is one tenant the daemon serves.
type tenantCtx struct {
	tenant             tenant.Tenant
	db                 *sql.DB // source reads and chain writes
	adminDB            *sql.DB // admin: onboarding writes to branch_zatca_config
	cfg                *config.Config
	encKey             *secutil.Key
	claims             queue.ClaimStore
	chain              queue.Chain
	providerFactory    processor.ProviderFactory
	ackWait            time.Duration
	maxDeliver         int
	startBranch        func(*tenantCtx, string, int64)
	expectedBranchesMu sync.RWMutex
	expectedBranches   map[int64]struct{}
	onboardingWG       sync.WaitGroup
	onboardingStateMu  sync.Mutex
	onboardingStopping bool
}

func (tc *tenantCtx) expectedBranchSnapshot() []int64 {
	tc.expectedBranchesMu.RLock()
	defer tc.expectedBranchesMu.RUnlock()
	branches := make([]int64, 0, len(tc.expectedBranches))
	for branchID := range tc.expectedBranches {
		branches = append(branches, branchID)
	}
	return branches
}

type getServiceFunc func(dbName string, branchID int64) (*zatca.Service, *config.Config, error)

// activeBranches tracks which branches already have a worker, and onboarding tracks which have an onboarding running.
var (
	activeMu          sync.Mutex
	activeBranches    = map[string]bool{}
	onboardingMu      sync.Mutex
	onboarding        = map[string]bool{}
	errTenantStopping = errors.New("tenant is being removed")
)

func branchKey(dbName string, branchID int64) string {
	return fmt.Sprintf("%s:%d", dbName, branchID)
}

func markBranchActive(dbName string, branchID int64) bool {
	activeMu.Lock()
	defer activeMu.Unlock()
	k := branchKey(dbName, branchID)
	if activeBranches[k] {
		return false
	}
	activeBranches[k] = true
	observability.SetActiveBranchWorkers(len(activeBranches))
	return true
}

func setBranchActive(dbName string, branchID int64) {
	activeMu.Lock()
	defer activeMu.Unlock()
	activeBranches[branchKey(dbName, branchID)] = true
	observability.SetActiveBranchWorkers(len(activeBranches))
}

func unmarkBranchActive(dbName string, branchID int64) {
	activeMu.Lock()
	defer activeMu.Unlock()
	delete(activeBranches, branchKey(dbName, branchID))
	observability.SetActiveBranchWorkers(len(activeBranches))
}

func beginOnboarding(dbName string, branchID int64) bool {
	onboardingMu.Lock()
	defer onboardingMu.Unlock()
	k := branchKey(dbName, branchID)
	if onboarding[k] {
		return false
	}
	onboarding[k] = true
	return true
}

func endOnboarding(dbName string, branchID int64) {
	onboardingMu.Lock()
	defer onboardingMu.Unlock()
	delete(onboarding, branchKey(dbName, branchID))
}

// runWorker consumes one branch's documents in order. The ordered stream partitions them by tenant and EGS.
func runWorker(js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, dbName string, branchID int64) {
	runWorkerContext(context.Background(), js, tc, getService, dbName, branchID)
}

func runWorkerContext(ctx context.Context, js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, dbName string, branchID int64) {
	subject := queue.OrderedSubject(dbName, branchID)
	ackWait := tc.ackWait
	if ackWait <= 0 {
		ackWait = 5 * time.Minute
	}
	maxDeliver := tc.maxDeliver
	if maxDeliver <= 0 {
		maxDeliver = 10
	}
	sub, err := js.PullSubscribe(subject, queue.OrderedConsumerName(dbName, branchID), nats.AckWait(ackWait), nats.MaxDeliver(maxDeliver))
	if err != nil {
		slog.Error("failed to subscribe branch worker",
			"step", "worker_subscribe",
			"status", "error",
			"tenant_id", tc.tenant.TenantKey,
			"db_name", dbName,
			"branch_id", branchID,
			"subject", subject,
			"error", observability.ScrubErrorString(err),
		)
		return
	}
	stream := queue.NewOrderedStream(tc.claims, tc.chain, &processor.BillPipeline{
		DB:              tc.db,
		ProviderFactory: tc.providerFactory,
		Service: func(branch int64) (*zatca.Service, *config.Config, error) {
			return getService(dbName, branch)
		},
	})
	slog.Info("ordered worker started",
		"step", "worker_lifecycle",
		"status", "started",
		"tenant_id", tc.tenant.TenantKey,
		"db_name", dbName,
		"branch_id", branchID,
		"subject", subject,
	)

	for {
		select {
		case <-ctx.Done():
			_ = sub.Unsubscribe()
			slog.Info("ordered worker stopped",
				"step", "worker_lifecycle",
				"status", "stopped",
				"tenant_id", tc.tenant.TenantKey,
				"db_name", dbName,
				"branch_id", branchID,
				"subject", subject,
			)
			return
		default:
		}
		fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		msgs, err := sub.Fetch(1, nats.Context(fetchCtx))
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				_ = sub.Unsubscribe()
				return
			}
			if !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
				slog.Error("failed to fetch branch messages",
					"step", "worker_fetch",
					"status", "error",
					"tenant_id", tc.tenant.TenantKey,
					"db_name", dbName,
					"branch_id", branchID,
					"subject", subject,
					"error", observability.ScrubErrorString(err),
				)
				time.Sleep(5 * time.Second)
			}
			continue
		}
		for _, raw := range msgs {
			handleDelivery(stream, tc, dbName, branchID, raw)
		}
	}
}

// handleDelivery runs one delivery. An envelope that can never be processed is terminated, so it is not redelivered. An
// envelope for another tenant or branch is terminated as well. Any other failure leaves the delivery for a redelivery.
func handleDelivery(stream *queue.OrderedStream, tc *tenantCtx, dbName string, branchID int64, raw *nats.Msg) {
	if raw == nil {
		slog.Warn("ignoring nil NATS delivery",
			"step", "bill_process",
			"status", "ignored",
			"db_name", dbName,
			"branch_id", branchID,
		)
		return
	}
	start := time.Now()
	ctx, natsMeta := observability.ExtractNATSContext(context.Background(), raw.Header)
	tenantID := tc.tenant.TenantKey
	if tenantID == "" {
		tenantID = natsMeta.TenantID
	}
	ctx = observability.WithCorrelation(ctx, observability.Correlation{
		TenantID:  tenantID,
		DBName:    dbName,
		BranchID:  branchID,
		RequestID: natsMeta.RequestID,
		UserID:    natsMeta.UserID,
	})

	spanAttrs := []attribute.KeyValue{
		attribute.String("tenant.id", tenantID),
		attribute.String("db.name", dbName),
		attribute.Int64("branch.id", branchID),
		attribute.String("messaging.system", "nats"),
		attribute.String("messaging.destination.name", raw.Subject),
	}
	if natsMeta.RequestID != "" {
		spanAttrs = append(spanAttrs, attribute.String("request.id", natsMeta.RequestID))
	}
	if natsMeta.UserID != "" {
		spanAttrs = append(spanAttrs, attribute.String("enduser.id", natsMeta.UserID))
	}
	ctx, span := observability.Tracer().Start(
		ctx,
		"zatca.bill.process",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(spanAttrs...),
	)
	defer span.End()

	msg, err := queue.DecodeEnvelope(raw.Data)
	if err != nil {
		dur := time.Since(start)
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		observability.RecordBillSubmission("invalid_envelope", dur)
		slog.ErrorContext(ctx, "terminating invalid envelope",
			"step", "bill_process",
			"status", "invalid_envelope",
			"duration_ms", dur.Milliseconds(),
			"subject", raw.Subject,
			"error", scrubbed.Error(),
		)
		_ = raw.Term()
		return
	}
	ctx = observability.WithCorrelation(ctx, observability.Correlation{
		BillID:  msg.ID,
		EventID: msg.EventID,
	})
	span.SetAttributes(
		attribute.Int64("erp.bill_id", msg.ID),
		attribute.String("erp.event_id", msg.EventID),
	)

	if msg.DBName != dbName || msg.BranchID != branchID || msg.TenantKey != tc.tenant.TenantKey {
		dur := time.Since(start)
		span.SetStatus(codes.Error, "envelope target mismatch")
		observability.RecordBillSubmission("wrong_target", dur)
		slog.ErrorContext(ctx, "terminating envelope for mismatched tenant or branch",
			"step", "bill_process",
			"status", "wrong_target",
			"duration_ms", dur.Milliseconds(),
			"subject", raw.Subject,
		)
		_ = raw.Term()
		return
	}

	err = stream.HandleMessage(ctx, msg, func() error { return raw.Ack() })
	dur := time.Since(start)
	switch {
	case err == nil:
		span.SetStatus(codes.Ok, "")
		observability.RecordBillSubmission("success", dur)
		slog.InfoContext(ctx, "bill processed",
			"step", "bill_process",
			"status", "ok",
			"duration_ms", dur.Milliseconds(),
		)
	case errors.Is(err, queue.ErrClaimInFlight), errors.Is(err, queue.ErrChainBusy):
		observability.RecordBillSubmission("in_flight", dur)
		slog.InfoContext(ctx, "document still in flight",
			"step", "bill_process",
			"status", "in_flight",
			"duration_ms", dur.Milliseconds(),
			"error", observability.ScrubErrorString(err),
		)
	case errors.Is(err, queue.ErrInvoiceRejected):
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		observability.RecordBillSubmission("rejected", dur)
		slog.ErrorContext(ctx, "ZATCA rejected verified bill",
			"step", "bill_process",
			"status", "rejected",
			"duration_ms", dur.Milliseconds(),
			"error", scrubbed.Error(),
		)
		alert(tc, fmt.Sprintf("bill %d of branch %d rejected by ZATCA", msg.ID, msg.BranchID), scrubbed)
	case errors.Is(err, queue.ErrOutcomeAmbiguous):
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		observability.RecordBillSubmission("ambiguous", dur)
		slog.ErrorContext(ctx, "ZATCA outcome for bill needs reconciliation",
			"step", "bill_process",
			"status", "ambiguous",
			"duration_ms", dur.Milliseconds(),
			"error", scrubbed.Error(),
		)
		alert(tc, fmt.Sprintf("bill %d of branch %d needs reconciliation with ZATCA", msg.ID, msg.BranchID), scrubbed)
	case errors.Is(err, queue.ErrRejectedInput), errors.Is(err, queue.ErrFingerprintConflict):
		outcome := "rejected_input"
		if errors.Is(err, queue.ErrFingerprintConflict) {
			outcome = "fingerprint_conflict"
		}
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		observability.RecordBillSubmission(outcome, dur)
		slog.ErrorContext(ctx, "bill not invoiced",
			"step", "bill_process",
			"status", outcome,
			"duration_ms", dur.Milliseconds(),
			"error", scrubbed.Error(),
		)
		alert(tc, fmt.Sprintf("bill %d of branch %d", msg.ID, msg.BranchID), scrubbed)
	default:
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		if deliveryBudgetExhausted(raw, tc.maxDeliver) && !errors.Is(err, queue.ErrClaimInFlight) && !errors.Is(err, queue.ErrChainBusy) {
			observability.RecordBillSubmission("terminal_failure", dur)
			if terminalErr := stream.FinalizePermanentFailure(ctx, msg, err, func() error { return raw.Ack() }); terminalErr == nil {
				slog.ErrorContext(ctx, "bill reached delivery limit; recorded local terminal failure",
					"step", "bill_process",
					"status", "terminal_failure",
					"duration_ms", dur.Milliseconds(),
					"error", scrubbed.Error(),
				)
				alert(tc, fmt.Sprintf("bill %d of branch %d reached the retry limit", msg.ID, msg.BranchID), scrubbed)
				return
			}
			_ = raw.Term()
			slog.ErrorContext(ctx, "bill could not be finalized after retry limit; terminated delivery",
				"step", "bill_process",
				"status", "terminal_failure",
				"duration_ms", dur.Milliseconds(),
				"error", scrubbed.Error(),
			)
			alert(tc, fmt.Sprintf("bill %d of branch %d could not be finalized after the retry limit", msg.ID, msg.BranchID), scrubbed)
			return
		}
		observability.RecordBillSubmission("retry", dur)
		slog.ErrorContext(ctx, "bill failed without ACK; will be retried",
			"step", "bill_process",
			"status", "retry",
			"duration_ms", dur.Milliseconds(),
			"error", scrubbed.Error(),
		)
		alert(tc, fmt.Sprintf("bill %d of branch %d", msg.ID, msg.BranchID), scrubbed)
	}
}

func deliveryBudgetExhausted(raw *nats.Msg, maxDeliver int) bool {
	if raw == nil || maxDeliver < 1 {
		return false
	}
	meta, err := raw.Metadata()
	return err == nil && meta != nil && int(meta.NumDelivered) >= maxDeliver
}

// sendAlertEmail sends each alert. A test replaces it to capture the alerts.
var sendAlertEmail = sendAlert

// runOnboardBranch executes branch onboarding. Tests may replace it to verify
// trace propagation and redaction without a live MySQL/SDK runtime.
var runOnboardBranch = processor.OnboardBranchContext

// markOnboardStarted synchronously marks a branch's onboard_state as "csr"
// before acknowledging the NATS onboard request. Tests may replace it.
var markOnboardStarted = processor.MarkOnboardStartedContext

func alert(tc *tenantCtx, what string, err error) {
	if tc.tenant.AlertEmail != "" {
		sendAlertEmail(tc.tenant.AlertEmail, what, tc.tenant.DBName, err)
	}
}

// runOnboardResponder answers the onboarding requests of one tenant. A request is checked and answered at once. Then one
// goroutine onboards the branch with the OTP, which is held in memory only, and writes the result to branch_zatca_config.
// The request is a core NATS message on a subject outside the stream, so no copy of the OTP is stored.
func runOnboardResponder(nc *nats.Conn, js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, wg *sync.WaitGroup) error {
	_, err := subscribeOnboardResponder(nc, js, tc, getService, wg)
	return err
}

func subscribeOnboardResponder(nc *nats.Conn, js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, wg *sync.WaitGroup) (*nats.Subscription, error) {
	dbName := tc.tenant.DBName
	sub, err := nc.QueueSubscribe(queue.OnboardWildcard(dbName), "zatca-onboarders", func(m *nats.Msg) {
		// Extract NATS trace and correlation headers BEFORE replying or spawning
		// the onboarding goroutine so distributed trace context survives the async handoff.
		reqCtx, natsMeta := observability.ExtractNATSContext(context.Background(), m.Header)
		tenantID := tc.tenant.TenantKey
		if tenantID == "" {
			tenantID = natsMeta.TenantID
		}
		reqCtx = observability.WithCorrelation(reqCtx, observability.Correlation{
			TenantID:  tenantID,
			DBName:    dbName,
			RequestID: natsMeta.RequestID,
			UserID:    natsMeta.UserID,
		})

		req, err := queue.DecodeOnboardRequest(m.Data)
		if err == nil {
			reqCtx = observability.WithCorrelation(reqCtx, observability.Correlation{BranchID: req.BranchID})
			err = checkOnboardRequest(m.Subject, tc, req)
		}
		if err == nil && !beginOnboarding(dbName, req.BranchID) {
			err = errors.New("onboarding of this branch is already running")
		}
		stopping := false
		if err == nil {
			tc.onboardingStateMu.Lock()
			if tc.onboardingStopping {
				err = errTenantStopping
				stopping = true
			} else {
				tc.onboardingWG.Add(1)
			}
			tc.onboardingStateMu.Unlock()
		}
		if err == nil {
			db := tc.adminDB
			if db == nil {
				db = tc.db
			}
			if db != nil {
				prepCtx, cancel := context.WithTimeout(reqCtx, 3*time.Second)
				if markErr := markOnboardStarted(prepCtx, db, req.BranchID); markErr != nil {
					slog.WarnContext(reqCtx, "failed to mark onboarding started before reply",
						"step", "onboard_intake",
						"onboard_state", processor.OnboardStateCSR,
						"status", "warn",
						"error", observability.ScrubErrorString(markErr),
					)
				}
				cancel()
			}
		}
		replyOnboard(reqCtx, m, err)
		if err != nil {
			observability.RecordOnboardingAttempt("rejected", 0)
			slog.WarnContext(reqCtx, "onboarding request rejected",
				"step", "onboard_intake",
				"status", "rejected",
				"subject", m.Subject,
				"error", observability.ScrubErrorString(err),
			)
			if stopping {
				endOnboarding(dbName, req.BranchID)
			}
			return
		}
		asyncCtx := context.WithoutCancel(reqCtx)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer tc.onboardingWG.Done()
			defer endOnboarding(dbName, req.BranchID)
			onboardBranchContext(asyncCtx, js, tc, getService, wg, req, natsMeta)
		}()
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// checkOnboardRequest refuses a request for another tenant, or one whose subject does not name its branch.
func checkOnboardRequest(subject string, tc *tenantCtx, req queue.OnboardRequest) error {
	if req.DBName != tc.tenant.DBName || req.TenantKey != tc.tenant.TenantKey {
		return errors.New("the request is for another tenant")
	}
	if subject != queue.OnboardSubject(req.DBName, req.BranchID) {
		return errors.New("the request subject does not name its branch")
	}
	return nil
}

func replyOnboard(ctx context.Context, m *nats.Msg, cause error) {
	reply := queue.OnboardReply{Accepted: cause == nil}
	if cause != nil {
		reply.Error = observability.ScrubErrorString(cause)
	}
	data, err := json.Marshal(reply)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode onboarding reply",
			"step", "onboard_reply",
			"status", "error",
			"error", observability.ScrubErrorString(err),
		)
		return
	}
	if err := m.Respond(data); err != nil {
		slog.ErrorContext(ctx, "failed to reply to onboarding request",
			"step", "onboard_reply",
			"status", "error",
			"subject", m.Subject,
			"error", observability.ScrubErrorString(err),
		)
	}
}

// onboardBranch runs the onboarding of one branch. On success the branch's worker starts. On failure the tenant is alerted.
func onboardBranch(js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, wg *sync.WaitGroup, req queue.OnboardRequest) {
	onboardBranchContext(context.Background(), js, tc, getService, wg, req, observability.NATSContext{})
}

func onboardBranchContext(ctx context.Context, js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, wg *sync.WaitGroup, req queue.OnboardRequest, natsMeta observability.NATSContext) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	tenantID := tc.tenant.TenantKey
	if tenantID == "" {
		tenantID = natsMeta.TenantID
	}
	ctx = observability.WithCorrelation(ctx, observability.Correlation{
		TenantID:  tenantID,
		DBName:    req.DBName,
		BranchID:  req.BranchID,
		RequestID: natsMeta.RequestID,
		UserID:    natsMeta.UserID,
	})

	spanAttrs := []attribute.KeyValue{
		attribute.String("tenant.id", tenantID),
		attribute.String("db.name", req.DBName),
		attribute.Int64("branch.id", req.BranchID),
		attribute.String("messaging.system", "nats"),
		attribute.String("messaging.destination.name", queue.OnboardSubject(req.DBName, req.BranchID)),
	}
	if natsMeta.RequestID != "" {
		spanAttrs = append(spanAttrs, attribute.String("request.id", natsMeta.RequestID))
	}
	if natsMeta.UserID != "" {
		spanAttrs = append(spanAttrs, attribute.String("enduser.id", natsMeta.UserID))
	}
	ctx, span := observability.Tracer().Start(
		ctx,
		"zatca.branch.onboard",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(spanAttrs...),
	)
	defer span.End()

	slog.InfoContext(ctx, "processing branch onboard",
		"step", "onboard",
		"status", "started",
	)
	db := tc.db
	if tc.adminDB != nil {
		db = tc.adminDB
	}
	if err := runOnboardBranch(ctx, db, tc.cfg, req.BranchID, req.OTP, tc.encKey); err != nil {
		dur := time.Since(start)
		scrubbed := observability.ScrubErrorWithValues(err, req.OTP)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		observability.RecordOnboardingAttempt("error", dur)
		slog.ErrorContext(ctx, "branch onboarding failed",
			"step", "onboard",
			"status", "error",
			"duration_ms", dur.Milliseconds(),
			"error", scrubbed.Error(),
		)
		alert(tc, fmt.Sprintf("onboarding of branch %d", req.BranchID), scrubbed)
		return
	}
	dur := time.Since(start)
	span.SetStatus(codes.Ok, "")
	observability.RecordOnboardingAttempt("success", dur)
	slog.InfoContext(ctx, "branch onboarding completed",
		"step", "onboard",
		"status", "ok",
		"duration_ms", dur.Milliseconds(),
	)
	if tc.startBranch != nil {
		tc.startBranch(tc, req.DBName, req.BranchID)
		return
	}
	spawnBranchWorkers(js, tc, getService, wg, req.DBName, req.BranchID)
}

// spawnBranchWorkers starts the ordered worker of a branch, unless it is already running.
func spawnBranchWorkers(js nats.JetStreamContext, tc *tenantCtx, getService getServiceFunc, wg *sync.WaitGroup, dbName string, branchID int64) {
	if !markBranchActive(dbName, branchID) {
		return
	}
	slog.Info("spawning ordered worker for branch",
		"step", "worker_lifecycle",
		"status", "spawning",
		"tenant_id", tc.tenant.TenantKey,
		"db_name", dbName,
		"branch_id", branchID,
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer unmarkBranchActive(dbName, branchID)
		runWorker(js, tc, getService, dbName, branchID)
	}()
}
