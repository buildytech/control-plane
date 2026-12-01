package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// YooKassa: POST /v3/payments with Basic shopId:secretKey and an Idempotence-Key; a redirect confirmation; a receipt
// (54-FZ) with the buyer's email. Webhooks (notification objects) are not signed by YooKassa, so in live mode the
// payment is fetched back from the API before it is trusted. https://yookassa.ru/developers/api
type YooKassa struct {
	live           bool
	shopID, secret string
	fakeBase, api  string
	client         *http.Client
}

func (y *YooKassa) Name() string { return "yookassa" }
func (y *YooKassa) Live() bool   { return y.live }

func (y *YooKassa) http() *http.Client {
	if y.client != nil {
		return y.client
	}
	return &http.Client{Timeout: 20 * time.Second}
}

type ykAmount struct {
	Value    string `json:"value"`
	Currency string `json:"currency"`
}

type ykPayment struct {
	ID           string            `json:"id"`
	Status       string            `json:"status"`
	Amount       ykAmount          `json:"amount"`
	Metadata     map[string]string `json:"metadata"`
	Confirmation *struct {
		URL string `json:"confirmation_url"`
	} `json:"confirmation"`
}

func (y *YooKassa) Create(ctx context.Context, p Payment) (string, string, error) {
	if !y.live {
		id := "fake-yk-" + p.ID
		return y.fakeBase + "/yookassa/" + p.ID, id, nil
	}
	body := map[string]any{
		"amount":       ykAmount{money(p.Amount), p.Currency},
		"capture":      true,
		"confirmation": map[string]string{"type": "redirect", "return_url": p.ReturnURL},
		"description":  p.Description,
		"metadata":     map[string]string{"payment_id": p.ID},
		"receipt": map[string]any{
			"customer": map[string]string{"email": p.Email},
			"items": []map[string]any{{
				"description":     p.Description,
				"quantity":        "1.00",
				"amount":          ykAmount{money(p.Amount), p.Currency},
				"vat_code":        1,
				"payment_mode":    "full_prepayment",
				"payment_subject": "service",
			}},
		},
	}
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, y.api+"/payments", bytes.NewReader(raw))
	req.SetBasicAuth(y.shopID, y.secret)
	req.Header.Set("Idempotence-Key", p.ID)
	req.Header.Set("Content-Type", "application/json")
	res, err := y.http().Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		return "", "", fmt.Errorf("yookassa: create payment: HTTP %d", res.StatusCode)
	}
	var yp ykPayment
	if err := json.Unmarshal(out, &yp); err != nil || yp.Confirmation == nil {
		return "", "", fmt.Errorf("yookassa: unexpected answer")
	}
	return yp.Confirmation.URL, yp.ID, nil
}

type ykNotification struct {
	Type   string    `json:"type"`
	Event  string    `json:"event"`
	Object ykPayment `json:"object"`
}

func (y *YooKassa) Parse(ctx context.Context, _ *http.Request, body []byte) (Event, error) {
	var n ykNotification
	if err := json.Unmarshal(body, &n); err != nil || n.Type != "notification" || n.Object.ID == "" {
		return Event{}, fmt.Errorf("yookassa: not a notification")
	}
	obj := n.Object
	if y.live { // trust only what the API says about this payment
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, y.api+"/payments/"+obj.ID, nil)
		req.SetBasicAuth(y.shopID, y.secret)
		res, err := y.http().Do(req)
		if err != nil {
			return Event{}, err
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if res.StatusCode != http.StatusOK || json.Unmarshal(raw, &obj) != nil {
			return Event{}, fmt.Errorf("yookassa: payment lookup failed: HTTP %d", res.StatusCode)
		}
	}
	amount, _ := strconv.ParseFloat(obj.Amount.Value, 64)
	status := "pending"
	switch obj.Status {
	case "succeeded":
		status = "succeeded"
	case "canceled":
		status = "canceled"
	}
	return Event{EventID: "yk:" + obj.ID + ":" + obj.Status, PaymentID: obj.Metadata["payment_id"], Status: status, Amount: amount, Currency: obj.Amount.Currency}, nil
}

func (y *YooKassa) Ack(w http.ResponseWriter, _ Event) { w.WriteHeader(http.StatusOK) }

func (y *YooKassa) FakeWebhook(p Payment, externalID string) (string, []byte, error) {
	n := ykNotification{Type: "notification", Event: "payment.succeeded", Object: ykPayment{
		ID: externalID, Status: "succeeded", Amount: ykAmount{money(p.Amount), p.Currency}, Metadata: map[string]string{"payment_id": p.ID},
	}}
	raw, err := json.Marshal(n)
	return "application/json", raw, err
}
