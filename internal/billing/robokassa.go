package billing

import (
	"context"
	"crypto/md5"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Robokassa: the buyer is sent to the payment page with SignatureValue = md5(MerchantLogin:OutSum:InvId[:OutSumCurrency]:Password1);
// the ResultURL notification carries SignatureValue = md5(OutSum:InvId:Password2) and is answered "OK<InvId>".
// https://docs.robokassa.ru/
type Robokassa struct {
	live                bool
	login, pass1, pass2 string
	test                bool
	fakeBase            string
}

func (k *Robokassa) Name() string { return "robokassa" }
func (k *Robokassa) Live() bool   { return k.live }

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (k *Robokassa) Create(_ context.Context, p Payment) (string, string, error) {
	inv := strconv.FormatInt(p.InvID, 10)
	sum := money(p.Amount)
	if !k.live {
		return k.fakeBase + "/robokassa/" + p.ID, "rk-" + inv, nil
	}
	parts := []string{k.login, sum, inv}
	q := url.Values{"MerchantLogin": {k.login}, "OutSum": {sum}, "InvId": {inv}, "Description": {p.Description}, "Email": {p.Email}, "Shp_pid": {p.ID}}
	if p.Currency != "" && p.Currency != "RUB" {
		q.Set("OutSumCurrency", p.Currency)
		parts = append(parts, p.Currency)
	}
	parts = append(parts, k.pass1, "Shp_pid="+p.ID)
	q.Set("SignatureValue", md5hex(strings.Join(parts, ":")))
	if k.test {
		q.Set("IsTest", "1")
	}
	return "https://auth.robokassa.ru/Merchant/Index.aspx?" + q.Encode(), "rk-" + inv, nil
}

func (k *Robokassa) Parse(_ context.Context, _ *http.Request, body []byte) (Event, error) {
	f, err := url.ParseQuery(string(body))
	if err != nil {
		return Event{}, fmt.Errorf("robokassa: bad form")
	}
	sum, inv, sig, pid := f.Get("OutSum"), f.Get("InvId"), f.Get("SignatureValue"), f.Get("Shp_pid")
	want := md5hex(sum + ":" + inv + ":" + k.pass2 + ":Shp_pid=" + pid)
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(sig)), []byte(want)) != 1 {
		return Event{}, fmt.Errorf("robokassa: bad signature")
	}
	amount, _ := strconv.ParseFloat(sum, 64)
	return Event{EventID: "rk:" + inv, PaymentID: pid, Status: "succeeded", Amount: amount}, nil
}

func (k *Robokassa) Ack(w http.ResponseWriter, ev Event) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte("OK" + strings.TrimPrefix(ev.EventID, "rk:")))
}

func (k *Robokassa) FakeWebhook(p Payment, _ string) (string, []byte, error) {
	sum, inv := money(p.Amount), strconv.FormatInt(p.InvID, 10)
	f := url.Values{"OutSum": {sum}, "InvId": {inv}, "Shp_pid": {p.ID}, "SignatureValue": {strings.ToUpper(md5hex(sum + ":" + inv + ":" + k.pass2 + ":Shp_pid=" + p.ID))}}
	return "application/x-www-form-urlencoded", []byte(f.Encode()), nil
}
