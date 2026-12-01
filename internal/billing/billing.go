// Package billing is the payment port with two gateways: YooKassa (RU, RUB, fiscal receipts under 54-FZ) and
// Robokassa (international, with currency). Mode "fake" never calls a gateway: Create returns a local confirmation
// page whose "Pay" button sends the gateway's own webhook format to the control plane, so the real webhook parsers and
// the ledger path are exercised. Mode "live" needs the gateway's credentials in the environment.
package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
)

// Payment is what the control plane asks a gateway to charge.
type Payment struct {
	ID          string // the control plane's payment record id (InvId / metadata)
	InvID       int64  // numeric id for Robokassa
	Amount      float64
	Currency    string
	Description string
	Email       string // receipt contact (54-FZ)
	ReturnURL   string
}

// Event is a verified webhook.
type Event struct {
	EventID   string // the gateway's id of this event (idempotency)
	PaymentID string // the control plane's payment id
	Status    string // "succeeded" | "canceled" | "pending"
	Amount    float64
	Currency  string
}

// Gateway is the port.
type Gateway interface {
	Name() string
	Live() bool
	// Create starts a payment and returns the page the buyer opens and the gateway's payment id.
	Create(ctx context.Context, p Payment) (confirmURL, externalID string, err error)
	// Parse verifies and decodes a webhook request. Ack writes the answer the gateway expects.
	Parse(ctx context.Context, r *http.Request, body []byte) (Event, error)
	Ack(w http.ResponseWriter, ev Event)
	// FakeWebhook builds the webhook body of a successful payment (fake mode only).
	FakeWebhook(p Payment, externalID string) (contentType string, body []byte, err error)
}

// ErrNotConfigured: a live gateway without its credentials.
var ErrNotConfigured = errors.New("billing: live mode needs the gateway credentials in the environment")

// New picks the gateway of the edition. fakeBase is the control plane's own URL prefix of the fake pages.
func New(gateway, mode, fakeBase string) (Gateway, error) {
	live := mode == "live"
	switch gateway {
	case "yookassa":
		g := &YooKassa{live: live, shopID: os.Getenv("CP_YOOKASSA_SHOP_ID"), secret: os.Getenv("CP_YOOKASSA_SECRET_KEY"), fakeBase: fakeBase, api: "https://api.yookassa.ru/v3"}
		if live && (g.shopID == "" || g.secret == "") {
			return nil, ErrNotConfigured
		}
		return g, nil
	case "robokassa":
		g := &Robokassa{live: live, login: os.Getenv("CP_ROBOKASSA_LOGIN"), pass1: os.Getenv("CP_ROBOKASSA_PASSWORD1"), pass2: os.Getenv("CP_ROBOKASSA_PASSWORD2"), test: os.Getenv("CP_ROBOKASSA_TEST") != "0", fakeBase: fakeBase}
		if live && (g.login == "" || g.pass1 == "" || g.pass2 == "") {
			return nil, ErrNotConfigured
		}
		if !live {
			g.login, g.pass1, g.pass2 = "fake-shop", "fake-password-1", "fake-password-2"
		}
		return g, nil
	}
	return nil, fmt.Errorf("billing: unknown gateway %q", gateway)
}

func money(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
