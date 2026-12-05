package mercadopago

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lea/mediplan-api/internal/domain"
	"github.com/lea/mediplan-api/internal/usecase/billing"
)

func sign(secret, manifest string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(manifest))
	return hex.EncodeToString(m.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	secret := "clave"
	good := "ts=1700000000,v1=" + sign(secret, "id:abc123;request-id:req-1;ts:1700000000;")
	cases := []struct {
		name               string
		secret, sig, reqID string
		dataID             string
		want               bool
	}{
		{"con firma válida, entonces se acepta", secret, good, "req-1", "abc123", true},
		{"con el id en mayúsculas, entonces se compara en minúsculas y se acepta", secret, good, "req-1", "ABC123", true},
		{"con otro id, entonces se rechaza", secret, good, "req-1", "otro", false},
		{"con otro request-id, entonces se rechaza", secret, good, "req-2", "abc123", false},
		{"con otra clave, entonces se rechaza", "otra", good, "req-1", "abc123", false},
		{"sin firma, entonces se rechaza", secret, "", "req-1", "abc123", false},
		{"con firma mal formada, entonces se rechaza", secret, "ts=1,v1=zzz", "req-1", "abc123", false},
		{"sin clave configurada, entonces se rechaza", "", good, "req-1", "abc123", false},
	}
	for _, c := range cases {
		t.Run("dado un aviso "+c.name, func(t *testing.T) {
			if got := VerifySignature(c.secret, c.sig, c.reqID, c.dataID); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}

func TestClient(t *testing.T) {
	var gotBody map[string]any
	var gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == "POST" && r.URL.Path == "/preapproval_plan":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":"plan1","status":"active","init_point":"https://mp/subscriptions/checkout?preapproval_plan_id=plan1","auto_recurring":{"transaction_amount":2999}}`))
		case r.Method == "GET" && r.URL.Path == "/preapproval_plan/plan1":
			_, _ = w.Write([]byte(`{"id":"plan1","status":"active","init_point":"https://mp/pagar","auto_recurring":{"transaction_amount":2999}}`))
		case r.Method == "GET" && r.URL.Path == "/preapproval/search":
			gotQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"paging":{"total":2},"results":[{"id":"pre-a","preapproval_plan_id":"plan1","status":"pending"},{"id":"pre-b","preapproval_plan_id":"plan1","status":"authorized","next_payment_date":"2026-12-22T10:00:00.000-03:00"}]}`))
		case r.Method == "GET" && r.URL.Path == "/preapproval/pre1":
			_, _ = w.Write([]byte(`{"id":"pre1","preapproval_plan_id":"plan1","status":"authorized","external_reference":"","next_payment_date":"2026-12-22T10:00:00.000-03:00","auto_recurring":{"transaction_amount":2999}}`))
		case r.Method == "GET" && r.URL.Path == "/authorized_payments/pay1":
			_, _ = w.Write([]byte(`{"id":1,"preapproval_id":"pre1"}`))
		case r.Method == "PUT" && r.URL.Path == "/preapproval/pre1":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/preapproval/boom":
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"message":"falla"}`))
		case r.URL.Path == "/preapproval/vacio":
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := New("TOKEN-SECRETO")
	c.baseURL = srv.URL
	ctx := context.Background()

	t.Run("dados los datos del pago, cuando se crea el plan, entonces manda mensual en pesos con la vuelta a la web y devuelve el enlace de pago", func(t *testing.T) {
		pl, err := c.CreatePlan(ctx, billing.PlanParams{Reason: "MediPlan Premium", AmountARS: 2999, BackURL: "https://web/premium/"})
		if err != nil || pl.ID != "plan1" || !pl.Active || pl.InitPoint != "https://mp/subscriptions/checkout?preapproval_plan_id=plan1" {
			t.Fatalf("%+v %v", pl, err)
		}
		ar := gotBody["auto_recurring"].(map[string]any)
		if gotAuth != "Bearer TOKEN-SECRETO" || gotBody["back_url"] != "https://web/premium/" || gotBody["reason"] != "MediPlan Premium" ||
			ar["currency_id"] != "ARS" || ar["frequency_type"] != "months" || ar["frequency"] != float64(1) || ar["transaction_amount"] != float64(2999) {
			t.Fatalf("pedido inesperado: %v", gotBody)
		}
	})
	t.Run("dado un plan existente, cuando se consulta, entonces trae el enlace y el precio", func(t *testing.T) {
		pl, err := c.GetPlan(ctx, "plan1")
		if err != nil || pl.InitPoint != "https://mp/pagar" || pl.AmountARS != 2999 {
			t.Fatalf("%+v %v", pl, err)
		}
	})
	t.Run("dado un plan al que se suscribieron, cuando se busca, entonces devuelve la suscripción autorizada con su próxima fecha de cobro en UTC", func(t *testing.T) {
		pa, err := c.SubscriptionOfPlan(ctx, "plan1")
		if err != nil || pa == nil || pa.ID != "pre-b" || pa.Status != "authorized" || pa.NextPaymentDate == nil || pa.NextPaymentDate.Format("2006-01-02T15:04") != "2026-12-22T13:00" {
			t.Fatalf("%+v %v", pa, err)
		}
		if gotQuery != "preapproval_plan_id=plan1" {
			t.Fatalf("consulta inesperada: %s", gotQuery)
		}
	})
	t.Run("dada una suscripción, cuando se consulta, entonces trae su plan y su estado", func(t *testing.T) {
		pa, err := c.Get(ctx, "pre1")
		if err != nil || pa.PlanID != "plan1" || pa.Status != "authorized" {
			t.Fatalf("%+v %v", pa, err)
		}
	})
	t.Run("dado un cobro autorizado, cuando se pide su suscripción, entonces devuelve el id", func(t *testing.T) {
		if id, err := c.AuthorizedPaymentSubscription(ctx, "pay1"); err != nil || id != "pre1" {
			t.Fatalf("%q %v", id, err)
		}
	})
	t.Run("dada una baja, cuando se cancela, entonces manda el estado cancelled", func(t *testing.T) {
		if err := c.Cancel(ctx, "pre1"); err != nil || gotBody["status"] != "cancelled" {
			t.Fatalf("%v %v", err, gotBody)
		}
	})
	t.Run("dada una suscripción inexistente, cuando se consulta, entonces es no encontrada", func(t *testing.T) {
		if _, err := c.Get(ctx, "vacio"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("dada una falla de Mercado Pago, cuando se consulta, entonces el error es 'no disponible' y no filtra la clave", func(t *testing.T) {
		_, err := c.Get(ctx, "boom")
		if !errors.Is(err, domain.ErrPaymentUnavailable) || strings.Contains(err.Error(), "TOKEN-SECRETO") {
			t.Fatalf("%v", err)
		}
	})
}
