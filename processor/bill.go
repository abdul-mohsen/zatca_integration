package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/zatca-go/zatca/client"
	"github.com/zatca-go/zatca/config"
	"github.com/zatca-go/zatca/invoice"
	"github.com/zatca-go/zatca/models"
	"github.com/zatca-go/zatca/observability"
	"github.com/zatca-go/zatca/provider"
	"github.com/zatca-go/zatca/queue"
	"github.com/zatca-go/zatca/zatca"
)

// ServiceFunc returns the ZATCA service of a branch and the branch's configuration.
type ServiceFunc func(branchID int64) (*zatca.Service, *config.Config, error)

// ProviderFactory creates the provider adapter for one branch. A nil factory
// keeps the production client path unchanged.
type ProviderFactory func(branchID int64, svc *zatca.Service, cfg *config.Config) (provider.Adapter, error)

// APIRequestBuilder creates the provider request from the stored signed XML.
// The default builder is apiRequest; the field exists so integration tests can
// exercise the daemon/provider boundary without invoking the external SDK.
type APIRequestBuilder func(svc *zatca.Service, signedXML string) (models.InvoiceRequest, error)

// BillPipeline is the fiscal pipeline of a sale. It verifies the bill, builds and signs its invoice under a booking, and
// submits the stored XML to ZATCA.
type BillPipeline struct {
	DB              *sql.DB
	Service         ServiceFunc
	Provider        provider.Adapter
	ProviderFactory ProviderFactory
	RequestBuilder  APIRequestBuilder
}

// Prepare loads and verifies the bill. A bill that cannot be reported is refused here, before any number is booked.
func (p *BillPipeline) Prepare(ctx context.Context, msg queue.Message) (queue.Prepared, error) {
	ctx, span := observability.Tracer().Start(
		ctx,
		"zatca.bill.prepare",
		trace.WithAttributes(
			attribute.Int64("branch.id", msg.BranchID),
			attribute.Int64("erp.bill_id", msg.ID),
			attribute.String("erp.event_id", msg.EventID),
		),
	)
	defer span.End()

	svc, cfg, err := p.Service(msg.BranchID)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return nil, err
	}
	bill, err := QueryBillByIDContext(ctx, p.DB, msg.ID)
	if errors.Is(err, sql.ErrNoRows) {
		outErr := fmt.Errorf("%w: bill %d does not exist", queue.ErrRejectedInput, msg.ID)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return nil, outErr
	}
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return nil, err
	}
	products, err := LoadProductsContext(ctx, p.DB, msg.ID)
	if err != nil {
		outErr := fmt.Errorf("load products failed for bill %d: %w", msg.ID, err)
		scrubbed := observability.ScrubError(outErr)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return nil, outErr
	}
	if err := verifyBill(cfg, msg, *bill, products); err != nil {
		outErr := fmt.Errorf("%w: bill %d: %v", queue.ErrRejectedInput, msg.ID, err)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return nil, outErr
	}
	issueTime, err := ParseDates(bill.EffectiveDate, bill.PaymentDue, bill.ID)
	if err != nil {
		outErr := fmt.Errorf("%w: bill %d: %v", queue.ErrRejectedInput, msg.ID, err)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return nil, outErr
	}
	span.SetStatus(codes.Ok, "")
	return &billDocument{svc: svc, cfg: cfg, bill: *bill, products: products, issueTime: issueTime}, nil
}

// Submit sends a committed invoice to ZATCA. A standard invoice is cleared, and a simplified one is reported. A rejection by
// ZATCA is an outcome, and so is an answer that needs reconciliation. Any other failure is technical, and the stored XML is
// sent again later.
func (p *BillPipeline) Submit(ctx context.Context, invoice queue.SignedInvoice) (queue.Outcome, error) {
	ctx, span := observability.Tracer().Start(
		ctx,
		"zatca.bill.submit",
		trace.WithAttributes(
			attribute.Int64("branch.id", invoice.BranchID),
			attribute.Int64("erp.bill_id", invoice.SourceID),
			attribute.String("zatca.invoice_kind", invoice.Kind),
			attribute.String("zatca.invoice_uuid", invoice.UUID),
		),
	)
	defer span.End()

	if err := invoice.Validate(); err != nil {
		outErr := fmt.Errorf("cannot submit bill %d: %w", invoice.SourceID, err)
		scrubbed := observability.ScrubError(outErr)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.Outcome{}, outErr
	}
	svc, cfg, err := p.Service(invoice.BranchID)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.Outcome{}, err
	}
	requestBuilder := p.RequestBuilder
	if requestBuilder == nil {
		requestBuilder = apiRequest
	}
	apiReq, err := requestBuilder(svc, invoice.SignedXML)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.Outcome{}, err
	}
	if apiReq.InvoiceHash != "" && apiReq.InvoiceHash != invoice.Hash {
		outErr := fmt.Errorf("stored hash of bill %d does not match its signed XML", invoice.SourceID)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return queue.Outcome{}, outErr
	}

	adapter, err := p.providerAdapter(invoice.BranchID, svc, cfg)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.Outcome{}, err
	}
	kind := provider.KindSimplified
	if invoice.Kind == queue.InvoiceStandard {
		kind = provider.KindStandard
	}
	resp, err := adapter.Submit(ctx, provider.Submission{
		Endpoint:  cfg.BaseURL(),
		Kind:      kind,
		Request:   apiReq,
		SignedXML: invoice.SignedXML,
	})
	if err != nil {
		outcome, rejErr := rejectionOutcome(invoice, err)
		if outcome.State != "" {
			span.SetAttributes(attribute.String("zatca.outcome", outcome.State))
		}
		if rejErr != nil {
			scrubbed := observability.ScrubError(rejErr)
			span.RecordError(scrubbed)
			span.SetStatus(codes.Error, scrubbed.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		return outcome, rejErr
	}
	if resp == nil {
		outErr := fmt.Errorf("ZATCA returned no response for bill %d", invoice.SourceID)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return queue.Outcome{}, outErr
	}
	outcome := responseOutcome(invoice.Kind, resp)
	span.SetAttributes(attribute.String("zatca.outcome", outcome.State))
	span.SetStatus(codes.Ok, "")
	return outcome, nil
}

func (p *BillPipeline) providerAdapter(branchID int64, svc *zatca.Service, cfg *config.Config) (provider.Adapter, error) {
	if p.Provider != nil {
		return p.Provider, nil
	}
	if p.ProviderFactory != nil {
		adapter, err := p.ProviderFactory(branchID, svc, cfg)
		if err != nil {
			return nil, fmt.Errorf("create provider for branch %d: %w", branchID, err)
		}
		if adapter == nil {
			return nil, fmt.Errorf("provider factory returned nil adapter for branch %d", branchID)
		}
		return adapter, nil
	}
	if svc == nil || svc.Client == nil {
		return nil, fmt.Errorf("production provider client is not configured for branch %d", branchID)
	}
	return provider.NewProduction(svc.Client), nil
}

// responseOutcome classifies a 2xx answer to an invoice of the given kind. ZATCA can answer 2xx and still refuse the invoice:
// top-level errors and error messages reject it, and so does a top-level status that is not the success value of the kind.
// An answer without that status is not accepted. Warnings, in the answer or in its validation results, accept it with a warning.
func responseOutcome(kind string, resp *models.InvoiceResponse) queue.Outcome {
	if len(resp.Errors) > 0 {
		code := resp.Errors[0].Code
		message := errorText(resp.Errors)
		if message == "" {
			message = "provider returned top-level errors"
		}
		return queue.Outcome{State: queue.OutcomeRejected, ProviderCode: code, Message: message}
	}
	if vr := resp.ValidationResults; vr != nil && len(vr.ErrorMessages) > 0 {
		message := validationText(vr.ErrorMessages)
		if message == "" {
			message = "provider returned validation errors"
		}
		return queue.Outcome{State: queue.OutcomeRejected, ProviderCode: vr.ErrorMessages[0].Code, Message: message}
	}
	want := successStatus(kind)
	if want == "" {
		return queue.Outcome{
			State:        queue.OutcomeRejected,
			ProviderCode: resp.Status,
			Message:      fmt.Sprintf("unsupported invoice kind %q", kind),
		}
	}
	status := providerStatus(kind, resp)
	if status != want {
		return queue.Outcome{State: queue.OutcomeRejected, ProviderCode: status, Message: fmt.Sprintf("the answer status %q is not %s", status, want)}
	}
	if len(resp.Warnings) > 0 {
		warning := resp.Warnings[0]
		return queue.Outcome{State: queue.OutcomeWarning, ProviderCode: warning.Code, Message: warning.Message}
	}
	if vr := resp.ValidationResults; vr != nil && len(vr.WarningMessages) > 0 {
		warning := vr.WarningMessages[0]
		return queue.Outcome{State: queue.OutcomeWarning, ProviderCode: warning.Code, Message: warning.Message}
	}
	return queue.Outcome{State: queue.OutcomeAccepted}
}

// providerStatus reads the endpoint-specific top-level status first. The
// legacy status field remains a compatibility fallback for older sandbox
// responses, but an endpoint's status is never inferred from validation data.
func providerStatus(kind string, resp *models.InvoiceResponse) string {
	if resp == nil {
		return ""
	}
	switch kind {
	case queue.InvoiceStandard:
		if resp.ClearanceStatus != "" {
			return resp.ClearanceStatus
		}
	case queue.InvoiceSimplified:
		if resp.ReportingStatus != "" {
			return resp.ReportingStatus
		}
	}
	return resp.Status
}

// successStatus is the top-level status of an answer that accepts an invoice of the kind. A standard invoice is cleared and a
// simplified one is reported. These are the success values the client tests use for each endpoint (client/client_test.go).
func successStatus(kind string) string {
	switch kind {
	case queue.InvoiceStandard:
		return "CLEARED"
	case queue.InvoiceSimplified:
		return "REPORTED"
	default:
		return ""
	}
}

// errorText joins the top-level errors of an answer into one text.
func errorText(errs []models.ErrorDetail) string {
	return joinTexts(errs, func(e models.ErrorDetail) string { return e.Message })
}

// validationText joins the messages of a validation result into one text.
func validationText(messages []models.ValidationMessage) string {
	return joinTexts(messages, func(m models.ValidationMessage) string { return m.Message })
}

// joinTexts joins the text of each item into one text, separated by semicolons.
func joinTexts[T any](items []T, text func(T) string) string {
	texts := make([]string, 0, len(items))
	for _, item := range items {
		texts = append(texts, text(item))
	}
	return strings.Join(texts, "; ")
}

// rejectionOutcome classifies an error from ZATCA. A 409 means ZATCA already holds an invoice with this UUID, for example after
// a crash. That answer is ambiguous, not a rejection, and it needs reconciliation. A 4xx answer is a rejection of the invoice,
// except for authentication, timeouts, and rate limits, which are technical. Any other error is technical.
func rejectionOutcome(invoice queue.SignedInvoice, err error) (queue.Outcome, error) {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusAlreadyReported || apiErr.StatusCode == http.StatusConflict) {
		if apiErr.Response != nil && (invoice.Kind == queue.InvoiceStandard || invoice.Kind == queue.InvoiceSimplified) {
			outcome := responseOutcome(invoice.Kind, apiErr.Response)
			if outcome.State == queue.OutcomeAccepted || outcome.State == queue.OutcomeWarning {
				return outcome, nil
			}
		}
	}
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
		return queue.Outcome{State: queue.OutcomeAmbiguous, ProviderCode: strconv.Itoa(apiErr.StatusCode), Message: apiErr.Body},
			fmt.Errorf("%w: bill %d (invoice %s): ZATCA already holds this invoice, so the outcome needs reconciliation",
				queue.ErrOutcomeAmbiguous, invoice.SourceID, invoice.UUID)
	}
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusAlreadyReported {
		return queue.Outcome{State: queue.OutcomeAmbiguous, ProviderCode: strconv.Itoa(apiErr.StatusCode), Message: apiErr.Body},
			fmt.Errorf("%w: bill %d (invoice %s): ZATCA already reported this invoice, so the outcome needs reconciliation",
				queue.ErrOutcomeAmbiguous, invoice.SourceID, invoice.UUID)
	}
	if errors.As(err, &apiErr) && isInvoiceRejection(apiErr.StatusCode) {
		return queue.Outcome{State: queue.OutcomeRejected, ProviderCode: strconv.Itoa(apiErr.StatusCode), Message: apiErr.Body}, nil
	}
	return queue.Outcome{}, fmt.Errorf("submit invoice to ZATCA: %w", err)
}

func isInvoiceRejection(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError
}

// billDocument is a verified bill, ready to be built under a booking.
type billDocument struct {
	svc       *zatca.Service
	cfg       *config.Config
	bill      BillRow
	products  []ProductRow
	issueTime time.Time
}

// Build builds the invoice with the booked UUID, ICV, and previous hash, then signs it and computes its hash and QR code.
// Nothing is sent to ZATCA here.
func (d *billDocument) Build(ctx context.Context, booking queue.Booking) (queue.SignedInvoice, error) {
	_, span := observability.Tracer().Start(
		ctx,
		"zatca.bill.sign",
		trace.WithAttributes(
			attribute.Int64("branch.id", booking.BranchID),
			attribute.Int64("erp.bill_id", d.bill.ID),
			attribute.Int64("zatca.icv", int64(booking.ICV)),
			attribute.String("zatca.invoice_uuid", booking.UUID),
		),
	)
	defer span.End()

	inv := buildBillInvoice(d.cfg, d.bill, d.products, d.issueTime, booking)
	xmlStr, err := inv.ToXML()
	if err != nil {
		outErr := fmt.Errorf("build XML of bill %d: %w", d.bill.ID, err)
		scrubbed := observability.ScrubError(outErr)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.SignedInvoice{}, outErr
	}
	signedXML, hash, err := d.svc.SDK.SignInvoice(xmlStr)
	if err != nil {
		outErr := fmt.Errorf("sign bill %d: %w", d.bill.ID, err)
		scrubbed := observability.ScrubError(outErr)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.SignedInvoice{}, outErr
	}
	apiReq, err := apiRequest(d.svc, signedXML)
	if err != nil {
		scrubbed := observability.ScrubError(err)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.SignedInvoice{}, err
	}
	if apiReq.UUID != booking.UUID {
		outErr := fmt.Errorf("signed bill %d carries UUID %s, not the booked %s",
			d.bill.ID, apiReq.UUID, booking.UUID)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return queue.SignedInvoice{}, outErr
	}
	invoiceHash := apiReq.InvoiceHash
	if invoiceHash == "" {
		invoiceHash = hash
	}
	if invoiceHash == "" {
		outErr := fmt.Errorf("signed bill %d has no invoice hash", d.bill.ID)
		span.RecordError(outErr)
		span.SetStatus(codes.Error, outErr.Error())
		return queue.SignedInvoice{}, outErr
	}
	qr, err := d.svc.SDK.GenerateQR(signedXML)
	if err != nil {
		outErr := fmt.Errorf("QR code of bill %d: %w", d.bill.ID, err)
		scrubbed := observability.ScrubError(outErr)
		span.RecordError(scrubbed)
		span.SetStatus(codes.Error, scrubbed.Error())
		return queue.SignedInvoice{}, outErr
	}
	kind := queue.InvoiceSimplified
	if inv.IsStandard() {
		kind = queue.InvoiceStandard
	}
	span.SetStatus(codes.Ok, "")
	return queue.SignedInvoice{
		SourceID:  d.bill.ID,
		BranchID:  booking.BranchID,
		UUID:      booking.UUID,
		ICV:       booking.ICV,
		PIH:       booking.PIH,
		Hash:      invoiceHash,
		Kind:      kind,
		SignedXML: signedXML,
		QR:        qr,
	}, nil
}

// verifyBill refuses a bill that cannot be reported, before any number is booked. The bill must belong to the envelope's branch,
// be a final sale, and carry the envelope's invoice UUID when it has one. The seller's VAT and EGS id come from the branch
// configuration, and the bill needs at least one line with a positive quantity and a price that is not negative.
func verifyBill(cfg *config.Config, msg queue.Message, bill BillRow, products []ProductRow) error {
	switch {
	case bill.BranchID != msg.BranchID:
		return fmt.Errorf("the bill belongs to branch %d, not %d", bill.BranchID, msg.BranchID)
	case bill.State < 1:
		return fmt.Errorf("the bill is not a final sale (state %d)", bill.State)
	case finalizedInvoiceID(bill) == "":
		return errors.New("the bill has no finalized invoice sequence")
	case bill.InvoiceUUID.Valid && bill.InvoiceUUID.String != msg.InvoiceUUID:
		return errors.New("the bill carries another invoice UUID")
	case cfg.Seller.VAT == "":
		return errors.New("the branch has no seller VAT number")
	case cfg.EGSID == "":
		return errors.New("the branch has no EGS id: onboard the branch first")
	case len(products) == 0:
		return errors.New("the bill has no lines")
	}
	for i := range products {
		if products[i].QuantityOrZero() <= 0 {
			return fmt.Errorf("line %d has no positive quantity", i+1)
		}
		if products[i].PriceOrZero() < 0 {
			return fmt.Errorf("line %d has a negative price", i+1)
		}
	}
	return nil
}

// apiRequest derives the ZATCA request of a signed invoice. It is deterministic, so a stored XML gives the same request
// every time it is sent.
func apiRequest(svc *zatca.Service, signedXML string) (models.InvoiceRequest, error) {
	apiJSON, err := svc.SDK.GenerateAPIRequest(signedXML)
	if err != nil {
		return models.InvoiceRequest{}, fmt.Errorf("generate API request: %w", err)
	}
	var req models.InvoiceRequest
	if err := json.Unmarshal([]byte(apiJSON), &req); err != nil {
		return models.InvoiceRequest{}, fmt.Errorf("parse API request: %w", err)
	}
	return req, nil
}

// buildBillInvoice constructs the invoice (type 388) under a booking. It uses the booked UUID, ICV, and previous hash, and
// never chooses its own.
func buildBillInvoice(cfg *config.Config, b BillRow, products []ProductRow, issueTime time.Time, booking queue.Booking) *invoice.Invoice {
	isStandard := b.BuyerVAT.Valid && b.BuyerVAT.String != ""
	inv := &invoice.Invoice{
		ID:               finalizedInvoiceID(b),
		UUID:             booking.UUID,
		IssueDate:        issueTime,
		IssueTime:        issueTime,
		TypeCode:         invoice.TypeInvoice,
		DocumentCurrency: "SAR",
		TaxCurrency:      "SAR",
		Supplier: invoice.Party{
			RegistrationName:   cfg.Seller.Name,
			RegistrationNameAR: cfg.Seller.NameAR,
			VAT:                cfg.Seller.VAT,
			SchemeID:           cfg.Seller.CRN,
			ID:                 cfg.Seller.CRN,
			Street:             cfg.Seller.Street,
			Building:           cfg.Seller.Building,
			District:           cfg.Seller.District,
			City:               cfg.Seller.City,
			PostalCode:         cfg.Seller.PostalCode,
			Country:            cfg.Seller.Country,
		},
		Customer:            buildCustomer(b, isStandard),
		PreviousInvoiceHash: booking.PIH,
		InvoiceCounterValue: int(booking.ICV),
		PaymentMeans:        paymentMeans(b),
		Lines:               buildLines(products),
	}
	if isStandard {
		inv.SubType = invoice.SubTypeStandard
	} else {
		inv.SubType = invoice.SubTypeSimplified
	}
	return inv
}

// finalizedInvoiceID is the printed identity shared by the backend PDF and
// the ZATCA XML. The backend stores the sequence as a numeric value, so
// normalizing it here keeps both representations byte-for-byte equivalent.
func finalizedInvoiceID(b BillRow) string {
	if !b.SeqNumber.Valid {
		return ""
	}
	sequence := strings.TrimSpace(b.SeqNumber.String)
	value, err := strconv.ParseUint(sequence, 10, 64)
	if err != nil || value == 0 {
		return ""
	}
	return fmt.Sprintf("INV-%d", value)
}

func paymentMeans(b BillRow) string {
	if b.PaymentMethod.Valid && b.PaymentMethod.String != "" {
		return b.PaymentMethod.String
	}
	return invoice.PaymentCash
}

// buildCustomer builds the Customer party from BillRow.
func buildCustomer(b BillRow, isStandard bool) invoice.Party {
	customer := invoice.Party{
		RegistrationName: func() string {
			if b.UserName.Valid {
				return b.UserName.String
			}
			return "Customer"
		}(),
		Country: "SA",
	}

	if isStandard {
		customer.VAT = b.BuyerVAT.String
		if b.BuyerCompany.Valid && b.BuyerCompany.String != "" {
			customer.RegistrationName = b.BuyerCompany.String
		} else if b.BuyerName.Valid && b.BuyerName.String != "" {
			customer.RegistrationName = b.BuyerName.String
		}
		if b.BuyerStreet.Valid && b.BuyerStreet.String != "" {
			customer.Street = b.BuyerStreet.String
		} else if b.BuyerAddress.Valid && b.BuyerAddress.String != "" {
			customer.Street = b.BuyerAddress.String
		}
		if b.BuyerBuilding.Valid && b.BuyerBuilding.String != "" {
			customer.Building = b.BuyerBuilding.String
		}
		if b.BuyerDistrict.Valid && b.BuyerDistrict.String != "" {
			customer.District = b.BuyerDistrict.String
		}
		if b.BuyerCity.Valid && b.BuyerCity.String != "" {
			customer.City = b.BuyerCity.String
		}
		if b.BuyerPostalCode.Valid && b.BuyerPostalCode.String != "" {
			customer.PostalCode = b.BuyerPostalCode.String
		}
		if b.BuyerCountry.Valid && b.BuyerCountry.String != "" {
			customer.Country = b.BuyerCountry.String
		}
		if b.BuyerSchemeID.Valid && b.BuyerSchemeID.String != "" {
			customer.SchemeID = b.BuyerSchemeID.String
		}
		if b.BuyerRegistration.Valid && b.BuyerRegistration.String != "" {
			customer.ID = b.BuyerRegistration.String
		}
	}
	return customer
}

// buildLines converts ProductRows into invoice LineItems.
func buildLines(products []ProductRow) []invoice.LineItem {
	var lines []invoice.LineItem
	for i, p := range products {
		lineName := "product"
		if p.Name.Valid && p.Name.String != "" {
			lineName = p.Name.String
		} else if p.ProductID.Valid {
			lineName = fmt.Sprintf("product-%d", p.ProductID.Int64)
		}

		li := invoice.LineItem{
			ID:          fmt.Sprintf("%d", i+1),
			Name:        lineName,
			Quantity:    p.QuantityOrZero(),
			UnitCode:    "PCE",
			UnitPrice:   p.PriceOrZero(),
			Discount:    0,
			TaxCategory: invoice.TaxStandard,
			TaxPercent:  p.VATOrZero(),
		}
		lines = append(lines, li)
	}
	return lines
}
