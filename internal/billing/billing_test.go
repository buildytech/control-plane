package billing

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFakeRoundTrip(t *testing.T) {
	for _, gw := range []string{"yookassa", "robokassa"} {
		g, err := New(gw, "fake", "/_cp/fakepay")
		if err != nil {
			t.Fatal(err)
		}
		p := Payment{ID: "pay123", InvID: 42, Amount: 2000, Currency: "RUB", Description: "Start", Email: "a@example.ru"}
		u, ext, err := g.Create(context.Background(), p)
		if err != nil || !strings.HasPrefix(u, "/_cp/fakepay/"+gw+"/") || ext == "" {
			t.Fatalf("%s create: %q %q %v", gw, u, ext, err)
		}
		_, body, err := g.FakeWebhook(p, ext)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := g.Parse(context.Background(), httptest.NewRequest("POST", "/", nil), body)
		if err != nil || ev.Status != "succeeded" || ev.PaymentID != "pay123" || ev.Amount != 2000 || ev.EventID == "" {
			t.Fatalf("%s parse: %+v %v", gw, ev, err)
		}
	}
}

func TestRobokassaRejectsForgedSignature(t *testing.T) {
	g, _ := New("robokassa", "fake", "")
	_, err := g.Parse(context.Background(), nil, []byte("OutSum=1.00&InvId=1&Shp_pid=x&SignatureValue=00"))
	if err == nil {
		t.Fatal("forged signature accepted")
	}
}

func TestLiveNeedsCredentials(t *testing.T) {
	t.Setenv("CP_YOOKASSA_SHOP_ID", "")
	t.Setenv("CP_ROBOKASSA_LOGIN", "")
	for _, gw := range []string{"yookassa", "robokassa"} {
		if _, err := New(gw, "live", ""); err == nil {
			t.Errorf("%s live without credentials accepted", gw)
		}
	}
}

func TestRobokassaLiveSignature(t *testing.T) {
	t.Setenv("CP_ROBOKASSA_LOGIN", "shop")
	t.Setenv("CP_ROBOKASSA_PASSWORD1", "p1")
	t.Setenv("CP_ROBOKASSA_PASSWORD2", "p2")
	g, err := New("robokassa", "live", "")
	if err != nil {
		t.Fatal(err)
	}
	u, _, _ := g.Create(context.Background(), Payment{ID: "x", InvID: 7, Amount: 10, Currency: "EUR", Description: "d"})
	want := md5hex("shop:10.00:7:EUR:p1:Shp_pid=x")
	if !strings.Contains(u, "SignatureValue="+want) || !strings.Contains(u, "OutSumCurrency=EUR") || !strings.Contains(u, "IsTest=1") {
		t.Fatalf("url %s", u)
	}
}
