// Copyright © 2026 Hanzo AI. MIT License.

package commerce

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"hanzo.ai/cloud/client"
	notifypeer "hanzo.ai/cloud/client/notify"
	commercemail "hanzo.ai/commerce/mail"
)

// mailOrg is the org commerce's mail is sent AS. notify resolves the provider
// credential by org (KMS orgs/<org>/notify/<provider>/*), and the platform's own
// mail — IAM's codes and invitations — goes out under the platform app's org, so
// commerce's does too.
const mailOrg = "hanzo"

// sendNotifyMail is the peer-plane delivery hook; production always calls
// notifypeer.NotifySend.
var sendNotifyMail = notifypeer.NotifySend

// notifyMail is commerce's mail.Sender and mail.KeyedSender: one notify send per
// recipient, over the internal plane, so commerce holds no mail credential of its
// own and there is one sender in the fleet. Keyed sends propagate Commerce's
// deterministic Idempotency-Key into NotifySend so notify_keys enforces
// at-most-once provider delivery and returns a durable provider receipt.
type notifyMail struct{}

var (
	_ commercemail.Sender      = notifyMail{}
	_ commercemail.KeyedSender = notifyMail{}
)

// SendKeyed delivers one customer message with a deterministic effect identifier
// (Idempotency-Key) enforced by Hanzo Notify's sealed notify_keys store.
func (notifyMail) SendKeyed(ctx context.Context, req commercemail.DispatchRequest) (rcpt commercemail.DeliveryReceipt, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("mail: the notify send panicked: %v", r)
		}
	}()
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return commercemail.DeliveryReceipt{}, &commercemail.PreDispatchError{
			Err: errors.New("mail: keyed dispatch requires a non-empty idempotency key"),
		}
	}
	to := strings.TrimSpace(req.To)
	if to == "" {
		return commercemail.DeliveryReceipt{}, &commercemail.PreDispatchError{
			Err: errors.New("mail: recipient is required"),
		}
	}
	sent, err := sendNotifyMail(ctx, &client.Send{
		Org:            mailOrg,
		Channel:        "email",
		To:             to,
		Subject:        req.Subject,
		Body:           req.Body,
		IdempotencyKey: key,
	})
	if err != nil {
		return commercemail.DeliveryReceipt{}, err
	}
	out := commercemail.DeliveryReceipt{IdempotencyKey: key}
	if sent != nil {
		out.Provider = sent.Provider
		out.MessageID = sent.MessageID
	}
	return out, nil
}

// Send delivers one plain-text message to every address in to, and reports every
// recipient that was not reached by its position, never by its address. A panic on
// the way is this send's error, never the process's: it runs inside the binary that
// serves every money path.
func (notifyMail) Send(ctx context.Context, to []string, subject, body string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("mail: the notify send panicked: %v", r)
		}
	}()
	idemKey := ""
	if len(to) == 1 {
		idemKey = strings.TrimSpace(commercemail.IdempotencyKey(ctx))
	}
	var errs []error
	for i, addr := range to {
		if _, err := sendNotifyMail(ctx, &client.Send{
			Org:            mailOrg,
			Channel:        "email",
			To:             addr,
			Subject:        subject,
			Body:           body,
			IdempotencyKey: idemKey,
		}); err != nil {
			errs = append(errs, fmt.Errorf("recipient %d of %d: %w", i+1, len(to), err))
		}
	}
	return errors.Join(errs...)
}
