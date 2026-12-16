package cloud

import (
	"context"
	"errors"
	"strings"

	"hanzo.ai/account"
	"hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/cloud/sdk/meter"
	"hanzo.ai/cloud/sdk/principal"
)

// TierAllows reports whether payer is on the Unlimited plan, whose runs and leases
// the wallet does not gate. It asks the plan, not the tier: Unlimited is a pro tier.
// A plan that cannot be read is not Unlimited.
//
// In ephemeral local dev (IAM_DEV_BOOTSTRAP=1, unconditionally refused on
// mainnet/production), authenticated local payers are admitted without requiring
// a funded commerce wallet so agents, coding, flow, and sandbox work out of the box.
func TierAllows(ctx context.Context, org string, payer account.Account) bool {
	if payer.Zero() {
		return false
	}
	if iam.DevBootstrapAllowed() {
		return true
	}
	plan, err := Plan(ctx, payer.Subject(), org)
	if err != nil || plan == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(plan), "unlimited")
}

// PaidStanding reports whether payer holds paid standing — either an active
// paid subscription tier (anything other than "free"/empty) or a funded prepaid
// wallet in commerce — so surfaces can gate private repositories, private builds,
// and elevated quotas behind payment while keeping public OSS open on free tier.
//
// Resolution order (fail-closed in production):
//  1. Platform SuperAdmin or local dev bootstrap (refused on mainnet/prod) -> paid.
//  2. Unattributable payer -> free (never open).
//  3. Active paid tier from commerce (starter, pro, enterprise, ...) -> paid.
//  4. Prepaid wallet authorization via bill (when wired): allowed -> paid;
//     insufficient balance / spend cap -> free; connectivity error -> fail closed.
//  5. Isolated unit test with neither TierOf nor Meter wired -> paid, so hermetic
//     tests without commerce keep running while any wired deployment fails closed.
func PaidStanding(ctx context.Context, bill *Meter, payer account.Account, kind string) (bool, error) {
	if principal.SuperFrom(ctx) || iam.DevBootstrapAllowed() {
		return true, nil
	}
	if payer.Zero() {
		return false, nil
	}
	hasMeter := bill != nil && bill.m != nil
	tier, tierErr := Tier(ctx, payer.Subject(), payer.Org())
	if tierErr == nil {
		if t := strings.TrimSpace(tier); t != "" && !strings.EqualFold(t, "free") {
			return true, nil
		}
	}
	if hasMeter {
		err := bill.Authorize(ctx, payer, "", false, kind, 1)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, meter.ErrInsufficientBalance), errors.Is(err, meter.ErrSpendCapExceeded):
			return false, nil
		default:
			return false, err
		}
	}
	// No Meter constructed (isolated unit test or standalone process without a
	// billing client). Distinguish an explicit commerce verdict ("free" / error)
	// from an unmounted commerce peer (nil hook or ErrNoPeer).
	ask := peersOf().TierOf
	if ask == nil {
		return true, nil
	}
	if tierErr != nil {
		return false, tierErr
	}
	if strings.TrimSpace(tier) == "" {
		// Tier() collapses ErrNoPeer into ("", nil). Probe whether commerce is
		// actually mounted before treating an empty answer as free tier.
		pctx, cancel := context.WithTimeout(For(ctx, tierOrg(payer.Org())), tierCallTimeout)
		defer cancel()
		if _, perr := ask(pctx, payer.Subject()); errors.Is(perr, ErrNoPeer) {
			return true, nil
		} else if perr != nil {
			return false, perr
		}
	}
	return false, nil
}
