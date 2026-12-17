package captable

// conversion.go reads the equity plans and the convertible instruments out of a
// tenant's tables and hands them to the rules in rules.go.

import (
	"context"
	"database/sql"
	"sort"
	"time"
)

// vestedToday is how much of total has vested today (UTC), from a start date text and
// a cliff and a term in years. A grant with no vesting term is fully vested; one with
// a term but no readable start date has vested nothing.
func vestedToday(total int64, start string, cliffYears, vestingYears int64) int64 {
	if vestingYears <= 0 {
		return total
	}
	s, ok := parseDate(start)
	if !ok {
		return 0
	}
	return vested(total, s, time.Now().UTC().Truncate(24*time.Hour), cliffYears*12, vestingYears*12)
}

// pool is what the equity plans hold, in shares.
type pool struct {
	// reserved is what the plans set aside.
	reserved int64
	// exercised is what grants already exercised took from the plans.
	exercised int64
	// available is what is still free to grant.
	available int64
}

// loadPool reads the pool. A plan's grants use it up while they are DRAFT, ACTIVE or
// EXERCISED. A grant that is EXPIRED or CANCELLED uses it up for good unless the plan
// returns cancelled grants to the pool (RETURN_TO_POOL), in which case it gives its
// shares back; RETIRE, HOLD_AS_CAPITAL_STOCK and DEFINED_PER_PLAN_SECURITY keep them
// out of the pool. A plan never has less than nothing available.
func loadPool(ctx context.Context, tx *sql.Tx, org string) (pool, error) {
	var p pool
	rows, err := tx.QueryContext(ctx, `
		SELECT ep.initial_shares_reserved, ep.default_cancellation_behavior,
		       CAST(COALESCE(SUM(CASE WHEN o.status IN ('DRAFT', 'ACTIVE', 'EXERCISED') THEN o.quantity ELSE 0 END), 0) AS BIGINT),
		       CAST(COALESCE(SUM(CASE WHEN o.status = 'EXERCISED' THEN o.quantity ELSE 0 END), 0) AS BIGINT),
		       CAST(COALESCE(SUM(CASE WHEN o.status IN ('EXPIRED', 'CANCELLED') THEN o.quantity ELSE 0 END), 0) AS BIGINT)
		FROM equity_plan ep
		LEFT JOIN option o ON o.equity_plan_id = ep.id AND o.company_id = ep.company_id
		WHERE ep.company_id = $1
		GROUP BY ep.id, ep.initial_shares_reserved, ep.default_cancellation_behavior`, org)
	if err != nil {
		return p, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reserved, open, exercised, lapsed int64
		var behavior string
		if err := rows.Scan(&reserved, &behavior, &open, &exercised, &lapsed); err != nil {
			return p, err
		}
		used := open
		if behavior != "RETURN_TO_POOL" {
			used += lapsed
		}
		p.reserved += reserved
		p.exercised += exercised
		p.available += max(reserved-used, 0)
	}
	return p, rows.Err()
}

// capitalization is the shares in the company before a round, not counting anything
// converting: every issued share, every granted option still open, and the pool still
// available to grant.
func capitalization(ctx context.Context, tx *sql.Tx, org string) (int64, error) {
	var issued, granted int64
	if err := tx.QueryRowContext(ctx, `
		SELECT
		  (SELECT CAST(COALESCE(SUM(quantity), 0) AS BIGINT) FROM share WHERE company_id = $1),
		  (SELECT CAST(COALESCE(SUM(quantity), 0) AS BIGINT) FROM option WHERE company_id = $2
		     AND status NOT IN ('EXERCISED', 'EXPIRED', 'CANCELLED'))`,
		org, org).Scan(&issued, &granted); err != nil {
		return 0, err
	}
	p, err := loadPool(ctx, tx, org)
	if err != nil {
		return 0, err
	}
	return issued + granted + p.available, nil
}

// conversions is what the company's ACTIVE SAFEs and convertible notes would convert
// into at a priced round's price, as of the day the round closed (today while it is
// open): a note's principal has by then earned its simple interest, and every
// security converts at the best price its terms allow (see convert). Rows come in
// the order the securities were issued.
func conversions(ctx context.Context, tx *sql.Tx, org string, price float64, closed *string) ([]captableConversion, error) {
	out := []captableConversion{}
	if price <= 0 {
		return out, nil
	}
	on := time.Now().UTC().Truncate(24 * time.Hour)
	if closed != nil {
		if d, ok := parseDate(*closed); ok {
			on = d
		}
	}
	base, err := capitalization(ctx, tx, org)
	if err != nil {
		return nil, err
	}

	type security struct {
		row    captableConversion
		terms  terms
		issued string
	}
	var all []security
	rows, err := tx.QueryContext(ctx, `
		SELECT sf.id, sf.public_id, sf.stakeholder_id, COALESCE(st.name, ''), sf.type,
		       sf.capital, sf.valuation_cap, sf.discount_rate, sf.mfn, sf.issue_date
		FROM safe sf
		LEFT JOIN stakeholder st ON st.id = sf.stakeholder_id
		WHERE sf.company_id = $1 AND sf.status = 'ACTIVE'`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, publicID, holder, name, kind string
		var capital float64
		var capAmt, disc sql.NullFloat64
		var mfn int64
		var issued sql.NullString
		if err := rows.Scan(&id, &publicID, &holder, &name, &kind, &capital, &capAmt, &disc, &mfn, &issued); err != nil {
			_ = rows.Close()
			return nil, err
		}
		when, _ := parseDate(issued.String)
		all = append(all, security{
			row: captableConversion{Capital: capital, Instrument: instrumentSafe, PublicID: publicID,
				StakeholderID: holder, StakeholderName: name},
			terms:  terms{capital: capital, cap: capAmt.Float64, discount: disc.Float64, post: kind == "POST_MONEY", mfn: mfn != 0, issued: when},
			issued: issued.String,
		})
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `
		SELECT cn.id, cn.public_id, cn.stakeholder_id, COALESCE(st.name, ''), cn.capital,
		       cn.conversion_cap, cn.discount_rate, cn.interest_rate, cn.mfn, cn.issue_date
		FROM convertible_note cn
		LEFT JOIN stakeholder st ON st.id = cn.stakeholder_id
		WHERE cn.company_id = $1 AND cn.status = 'ACTIVE'`, org)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, publicID, holder, name string
		var capital float64
		var capAmt, disc, rate sql.NullFloat64
		var mfn int64
		var issued sql.NullString
		if err := rows.Scan(&id, &publicID, &holder, &name, &capital, &capAmt, &disc, &rate, &mfn, &issued); err != nil {
			_ = rows.Close()
			return nil, err
		}
		when, ok := parseDate(issued.String)
		earned := 0.0
		if ok {
			earned = interest(capital, rate.Float64, when, on)
		}
		all = append(all, security{
			row: captableConversion{Capital: capital, Instrument: instrumentNote, Interest: earned, PublicID: publicID,
				StakeholderID: holder, StakeholderName: name},
			terms:  terms{capital: capital + earned, cap: capAmt.Float64, discount: disc.Float64, mfn: mfn != 0, issued: when},
			issued: issued.String,
		})
	}
	if err := closeRows(rows); err != nil {
		return nil, err
	}

	sort.SliceStable(all, func(i, j int) bool {
		if all[i].issued != all[j].issued {
			return all[i].issued < all[j].issued
		}
		return all[i].row.PublicID < all[j].row.PublicID
	})
	ts := make([]terms, len(all))
	for i, s := range all {
		ts[i] = s.terms
	}
	shares, _, _ := convert(price, float64(base), ts)
	for i, s := range all {
		s.row.Shares = shares[i]
		out = append(out, s.row)
	}
	return out, nil
}
