package esign

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	notifypeer "hanzo.ai/cloud/client/notify"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/brand"
	"hanzo.ai/cloud/sdk/env"
)

// Delivery is the invitation a signer is mailed when a document is sent: the link
// to the platform's signing page, in a letter from the org. It is best effort by
// design. The document is already out for signature when the mail is attempted, so
// a mail that fails is reported against its recipient and nothing is rolled back,
// and the links are in the answer whether or not any mail went.

// mailBudget bounds one invitation, so a provider that hangs costs the sender
// seconds and not the request.
const mailBudget = 10 * time.Second

// invite is one signer's invitation, before it is set as a letter.
type invite struct {
	To      string // the signer's address
	Name    string // the signer's name, empty when none was given
	Sender  string // who is asking: the sending principal, else the org
	Title   string // the document's title
	Subject string // the sender's own subject line, empty for the default
	Message string // the sender's covering message, empty for none
	Link    string // the signer's address on the signing page
}

// mailer delivers one invitation for org. A deployment's is notifyMail; a test hands
// in one that records what it was given.
type mailer func(ctx context.Context, org string, in invite) error

// notifyMail sends the invitation on the org's own notify credential, as that org:
// the same rail every app mails on, over the peer plane. The provider is notify's
// decision from what the org holds in KMS, so an org with none configured is
// refused there and the refusal comes back as this error.
func notifyMail(ctx context.Context, org string, in invite) error {
	subject, body, text := in.letter()
	_, err := notifypeer.NotifySend(cloud.For(ctx, org), &client.Send{
		Org: org, Channel: "email", To: in.To, Subject: subject, Body: body, Text: text,
	})
	return err
}

// letter is the invitation as a subject, an HTML body and its plain-text twin.
// Everything the sender or the signer typed is escaped in the HTML and carried as is
// in the text, so no name, title or message is ever markup.
func (in invite) letter() (subject, body, text string) {
	subject = oneLine(in.Subject)
	if subject == "" {
		subject = "Please sign: " + oneLine(in.Title)
	}
	hello := "Hello,"
	if in.Name != "" {
		hello = "Hello " + oneLine(in.Name) + ","
	}
	ask := oneLine(in.Sender) + " has asked you to review and sign " + oneLine(in.Title) + "."

	var h, t strings.Builder
	h.WriteString("<p>" + html.EscapeString(hello) + "</p>\n")
	h.WriteString("<p>" + html.EscapeString(ask) + "</p>\n")
	t.WriteString(hello + "\n\n" + ask + "\n\n")
	if msg := strings.TrimSpace(strings.ReplaceAll(in.Message, "\r", "")); msg != "" {
		for _, p := range strings.Split(msg, "\n\n") {
			if p = strings.TrimSpace(p); p != "" {
				h.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(p), "\n", "<br>") + "</p>\n")
			}
		}
		t.WriteString(msg + "\n\n")
	}
	link := html.EscapeString(in.Link)
	h.WriteString(`<p><a href="` + link + `">Review and sign</a></p>` + "\n")
	h.WriteString("<p>If the link does not open, copy this address into your browser:<br>" + link + "</p>\n")
	t.WriteString("Review and sign: " + in.Link + "\n")
	return subject, h.String(), t.String()
}

// oneLine is s as a single line: a title or a name must not carry a line break into
// a subject or a greeting.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// signingPage is the address of the page a signer's link opens: CLOUD_SIGN_URL when
// the deployment sets one, else /sign on the console of the deployment's brand
// (platform.hanzo.ai for Hanzo). It answers "" for a brand that runs no console and
// is given none, which leaves the links unmailed rather than pointing at a host
// that does not answer.
func signingPage() (string, error) {
	base := strings.TrimSpace(env.Or("CLOUD_SIGN_URL", ""))
	if base == "" {
		host := brand.For(cloud.Brand()).Console
		if host == "" {
			return "", nil
		}
		base = "https://" + host + "/sign"
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("CLOUD_SIGN_URL %q is not an http(s) address", base)
	}
	return u.String(), nil
}

// signingURL is the signer's address on the signing page: the page, the org that
// holds the document and the token that is the signer's whole credential. "" when
// the deployment has no signing page.
func (s state) signingURL(org, token string) string {
	if s.page == "" {
		return ""
	}
	u, err := url.Parse(s.page)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("o", org)
	q.Set("t", token)
	u.RawQuery = q.Encode()
	return u.String()
}

// deliver mails each signer their link and records the outcome on the link itself.
// It runs after the send is committed and never undoes it. A signer who has already
// signed or declined is not mailed again by a re-send.
func (o ops) deliver(ctx context.Context, org string, doc *docRow, signers []recipientRow, links []esignLink) {
	from := sender(ctx).name
	if from == "" {
		from = org
	}
	for i, r := range signers {
		l := &links[i]
		if page := o.s.State.signingURL(org, r.token); page != "" {
			l.SigningURL = &page
		}
		fail := func(why string) { l.Error = &why }
		switch {
		case r.signingStatus != "NOT_SIGNED":
			fail("already " + strings.ToLower(r.signingStatus))
		case l.SigningURL == nil:
			fail("this deployment has no signing page: set CLOUD_SIGN_URL")
		case o.s.State.mail == nil:
			fail("this deployment sends no mail")
		default:
			mctx, cancel := context.WithTimeout(ctx, mailBudget)
			err := o.s.State.mail(mctx, org, invite{
				To:      r.email,
				Name:    r.name,
				Sender:  from,
				Title:   doc.title,
				Subject: doc.subject.String,
				Message: doc.message.String,
				Link:    *l.SigningURL,
			})
			cancel()
			switch {
			case err == nil:
				l.Delivered = true
			case errors.Is(err, cloud.ErrNoPeer):
				fail("this deployment sends no mail")
			default:
				o.s.Log.Warn("esign invitation not delivered", "doc", doc.id, "recipient", r.id, "err", err)
				fail(clip(err.Error(), 300))
			}
		}
	}
}

// clip cuts s to at most n bytes at a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
