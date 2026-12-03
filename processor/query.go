package processor

import (
	"context"
	"database/sql"
	"fmt"
)

// QueryBillByID loads a single bill row by ID (for daemon consumption).
func QueryBillByID(db *sql.DB, billID int64) (*BillRow, error) {
	return QueryBillByIDContext(context.Background(), db, billID)
}

// QueryBillByIDContext loads a single bill row by ID using ctx.
func QueryBillByIDContext(ctx context.Context, db *sql.DB, billID int64) (*BillRow, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := `SELECT 
		b.id,
		CONCAT('https://ifritah.com/bill/', b.id) AS url,
		b.effective_date,
		b.payment_due_date,
		b.state,
		b.discount,
		b.branch_id,
		company.id as company_id,
		b.total_before_vat,
		b.total_vat,
		b.total,
		b.sequence_number,
		b.merchant_id,
		b.note,
		b.payment_method,
		b.userName,
		b.user_phone_number,
		company.name as company_name,
		company.vat_registration_number,
		store.address_name,
		cl.name as buyer_name,
		cl.company_name as buyer_company,
		cl.vat_number as buyer_vat,
		cl.address as buyer_address,
		cl.street as buyer_street,
		cl.building as buyer_building,
		cl.district as buyer_district,
		cl.city as buyer_city,
		cl.postal_code as buyer_postal_code,
		cl.country as buyer_country,
		cl.scheme_id as buyer_scheme_id,
		cl.registration_id as buyer_registration_id,
		b.invoice_uuid as invoice_uuid
	FROM bill b
	JOIN store on store.id = b.store_id
	JOIN company on company.id = store.company_id
	LEFT JOIN client cl on cl.id = b.client_id
	WHERE b.id = ?`

	var (
		b           BillRow
		url         sql.NullString
		state       sql.NullInt64
		discount    sql.NullFloat64
		totalBefore sql.NullFloat64
		totalVAT    sql.NullFloat64
		total       sql.NullFloat64
		merchantID  sql.NullInt64
		note        sql.NullString
		userPhone   sql.NullString
		vatReg      sql.NullString
		invoiceUUID sql.NullString
	)
	err := db.QueryRowContext(ctx, q, billID).Scan(
		&b.ID, &url, &b.EffectiveDate, &b.PaymentDue, &state, &discount, &b.BranchID, &b.CompanyID,
		&totalBefore, &totalVAT, &total, &b.SeqNumber, &merchantID, &note, &b.PaymentMethod,
		&b.UserName, &userPhone,
		&b.CompanyName, &vatReg, &b.AddressName,
		&b.BuyerName, &b.BuyerCompany, &b.BuyerVAT,
		&b.BuyerAddress, &b.BuyerStreet, &b.BuyerBuilding, &b.BuyerDistrict,
		&b.BuyerCity, &b.BuyerPostalCode, &b.BuyerCountry,
		&b.BuyerSchemeID, &b.BuyerRegistration,
		&invoiceUUID,
	)
	if err != nil {
		return nil, fmt.Errorf("query bill %d: %w", billID, err)
	}
	b.URL = url
	b.State = state.Int64
	b.InvoiceUUID = invoiceUUID
	return &b, nil
}

// QueryActiveBranches returns all active branch IDs for a given tenant database.
func QueryActiveBranches(db *sql.DB) ([]int64, error) {
	return QueryActiveBranchesContext(context.Background(), db)
}

// QueryActiveBranchesContext returns active branch IDs with the caller's deadline.
func QueryActiveBranchesContext(ctx context.Context, db *sql.DB) ([]int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT b.id FROM branches b JOIN company c ON c.id = b.company_id JOIN branch_zatca_config bz ON bz.branch_id = b.id WHERE b.is_active = 1 AND COALESCE(bz.zatca_production_username, '') != '' ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
