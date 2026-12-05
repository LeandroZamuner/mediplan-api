package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lea/mediplan-api/internal/domain"
)

type memStore struct {
	subs map[string]*domain.Subscription
}

func (m *memStore) ByUser(_ context.Context, id string) (*domain.Subscription, error) {
	if s, ok := m.subs[id]; ok {
		c := *s
		return &c, nil
	}
	return nil, domain.ErrNotFound
}
func (m *memStore) ByProviderRef(_ context.Context, _, ref string) (*domain.Subscription, error) {
	for _, s := range m.subs {
		if s.ProviderRef == ref && ref != "" {
			c := *s
			return &c, nil
		}
	}
	return nil, domain.ErrNotFound
}
func (m *memStore) Upsert(_ context.Context, s *domain.Subscription) error {
	c := *s
	m.subs[s.UserID] = &c
	return nil
}

type fakeGW struct {
	plans   map[string]*Plan
	subs    map[string]*Preapproval // suscripciones por id
	cancel  []string
	apPay   map[string]string
	failGet error
}

func (g *fakeGW) CreatePlan(_ context.Context, p PlanParams) (*Plan, error) {
	id := "plan-" + string(rune('0'+len(g.plans)+1))
	pl := &Plan{ID: id, InitPoint: "https://mp/pagar?plan=" + id, AmountARS: float64(p.AmountARS), Active: true}
	g.plans[id] = pl
	return pl, nil
}
func (g *fakeGW) GetPlan(_ context.Context, id string) (*Plan, error) {
	if pl, ok := g.plans[id]; ok {
		c := *pl
		return &c, nil
	}
	return nil, domain.ErrNotFound
}

// subscribe hace de la persona que paga desde el enlace de un plan.
func (g *fakeGW) subscribe(planID, id, status string, next *time.Time) *Preapproval {
	pa := &Preapproval{ID: id, PlanID: planID, Status: status, NextPaymentDate: next}
	g.subs[id] = pa
	return pa
}
func (g *fakeGW) SubscriptionOfPlan(_ context.Context, planID string) (*Preapproval, error) {
	if g.failGet != nil {
		return nil, g.failGet
	}
	var found *Preapproval
	for _, pa := range g.subs {
		if pa.PlanID == planID && (found == nil || pa.Status == "authorized") {
			c := *pa
			found = &c
		}
	}
	return found, nil
}
func (g *fakeGW) Get(_ context.Context, id string) (*Preapproval, error) {
	if g.failGet != nil {
		return nil, g.failGet
	}
	if pa, ok := g.subs[id]; ok {
		c := *pa
		return &c, nil
	}
	return nil, domain.ErrNotFound
}
func (g *fakeGW) AuthorizedPaymentSubscription(_ context.Context, id string) (string, error) {
	if s, ok := g.apPay[id]; ok {
		return s, nil
	}
	return "", domain.ErrNotFound
}
func (g *fakeGW) Cancel(_ context.Context, id string) error {
	g.cancel = append(g.cancel, id)
	g.subs[id].Status = "cancelled"
	return nil
}

func newPayments(subs ...*domain.Subscription) (*Payments, *memStore, *fakeGW) {
	st := &memStore{subs: map[string]*domain.Subscription{}}
	for _, s := range subs {
		st.subs[s.UserID] = s
	}
	gw := &fakeGW{plans: map[string]*Plan{}, subs: map[string]*Preapproval{}, apPay: map[string]string{}}
	svc := NewService(st, fakeUsage{})
	svc.now = func() time.Time { return now }
	p := NewPayments(svc, st, gw, PaymentsConfig{PriceARS: 2999, BackURL: "https://web/premium/"})
	p.now = func() time.Time { return now }
	return p, st, gw
}

var ana = &domain.User{ID: "u1", Email: "ana@mail.com"}

func TestCheckout(t *testing.T) {
	ctx := context.Background()
	t.Run("dada una cuenta gratis, cuando pide pagar, entonces recibe el enlace directo y sigue siendo gratis hasta que se confirme el pago", func(t *testing.T) {
		p, st, gw := newPayments()
		url, err := p.Checkout(ctx, ana)
		if err != nil || url != "https://mp/pagar?plan=plan-1" || len(gw.plans) != 1 {
			t.Fatalf("%q %v", url, err)
		}
		if tier, _ := p.svc.TierOf(ctx, "u1"); tier != domain.TierFree {
			t.Fatalf("antes de pagar debe ser gratis, es %s", tier)
		}
		if s := st.subs["u1"]; s.ProviderRef != "plan:plan-1" {
			t.Fatalf("debía guardar el plan pendiente: %+v", s)
		}
	})
	t.Run("dado un pago ya iniciado y sin completar, cuando vuelve a pedir pagar, entonces reutiliza el mismo enlace", func(t *testing.T) {
		p, _, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		if url, err := p.Checkout(ctx, ana); err != nil || len(gw.plans) != 1 || url != "https://mp/pagar?plan=plan-1" {
			t.Fatalf("creó %d planes, err=%v", len(gw.plans), err)
		}
	})
	t.Run("dado un pago ya iniciado con otro precio, cuando vuelve a pedir pagar, entonces crea un plan nuevo con el precio actual", func(t *testing.T) {
		p, _, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		p.cfg.PriceARS = 3500
		if _, err := p.Checkout(ctx, ana); err != nil || len(gw.plans) != 2 || gw.plans["plan-2"].AmountARS != 3500 {
			t.Fatalf("%v %+v", err, gw.plans)
		}
	})
	t.Run("dada una cuenta Premium vigente, cuando pide pagar, entonces se le avisa que ya es Premium", func(t *testing.T) {
		p, _, gw := newPayments(&domain.Subscription{UserID: "u1", Tier: domain.TierPremium, Status: domain.SubActive, Provider: Provider, ProviderRef: "x", CurrentPeriodEnd: at(10 * 24 * time.Hour)})
		if _, err := p.Checkout(ctx, ana); !errors.Is(err, domain.ErrAlreadyPremium) || len(gw.plans) != 0 {
			t.Fatalf("%v", err)
		}
	})
	t.Run("dado que pagó pero el aviso no llegó, cuando vuelve a pedir pagar, entonces se registra Premium y no se cobra de nuevo", func(t *testing.T) {
		p, st, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		next := now.AddDate(0, 1, 0)
		gw.subscribe("plan-1", "pre-9", "authorized", &next)
		if _, err := p.Checkout(ctx, ana); !errors.Is(err, domain.ErrAlreadyPremium) || st.subs["u1"].Tier != domain.TierPremium || st.subs["u1"].ProviderRef != "pre-9" {
			t.Fatalf("%v %+v", err, st.subs["u1"])
		}
	})
}

func TestSyncAndNotifications(t *testing.T) {
	ctx := context.Background()
	next := now.AddDate(0, 1, 0)
	setup := func() (*Payments, *memStore, *fakeGW) {
		p, st, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		return p, st, gw
	}
	t.Run("dado un pago confirmado desde el plan, cuando llega el aviso, entonces la cuenta de ese plan pasa a Premium hasta la próxima fecha de cobro", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-1", "pre-9", "authorized", &next)
		if err := p.HandleNotification(ctx, "subscription_preapproval", "pre-9"); err != nil {
			t.Fatal(err)
		}
		s := st.subs["u1"]
		if s.Tier != domain.TierPremium || s.Status != domain.SubActive || s.ProviderRef != "pre-9" || !s.CurrentPeriodEnd.Equal(next) {
			t.Fatalf("%+v", s)
		}
	})
	t.Run("dado un pago confirmado, cuando la persona vuelve a la app y se consulta, entonces pasa a Premium aunque el aviso no haya llegado", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-1", "pre-9", "authorized", &next)
		if err := p.Sync(ctx, "u1"); err != nil || st.subs["u1"].Tier != domain.TierPremium {
			t.Fatalf("%v %+v", err, st.subs["u1"])
		}
	})
	t.Run("dado que nadie se suscribió todavía al plan, cuando se consulta, entonces sigue gratis y pendiente", func(t *testing.T) {
		p, st, _ := setup()
		if err := p.Sync(ctx, "u1"); err != nil || st.subs["u1"].Tier != domain.TierFree || st.subs["u1"].ProviderRef != "plan:plan-1" {
			t.Fatalf("%v %+v", err, st.subs["u1"])
		}
	})
	t.Run("dado un cobro mensual autorizado, cuando llega su aviso, entonces se renueva el período", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-1", "pre-9", "authorized", &next)
		_ = p.HandleNotification(ctx, "subscription_preapproval", "pre-9")
		later := next.AddDate(0, 1, 0)
		gw.subs["pre-9"].NextPaymentDate = &later
		gw.apPay["cobro-2"] = "pre-9"
		if err := p.HandleNotification(ctx, "subscription_authorized_payment", "cobro-2"); err != nil {
			t.Fatal(err)
		}
		if !st.subs["u1"].CurrentPeriodEnd.Equal(later) {
			t.Fatalf("%+v", st.subs["u1"])
		}
	})
	t.Run("dado un aviso de una suscripción todavía pendiente, cuando llega, entonces sigue siendo gratis", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-1", "pre-9", "pending", nil)
		_ = p.HandleNotification(ctx, "subscription_preapproval", "pre-9")
		if st.subs["u1"].Tier != domain.TierFree {
			t.Fatalf("%+v", st.subs["u1"])
		}
	})
	t.Run("dado un aviso de una suscripción que no es nuestra o de otro tema, cuando llega, entonces se ignora sin error", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-ajeno", "pre-x", "authorized", &next)
		for _, c := range [][2]string{{"subscription_preapproval", "desconocida"}, {"subscription_preapproval", "pre-x"}, {"payment", "123"}, {"subscription_preapproval", ""}, {"subscription_authorized_payment", "nada"}} {
			if err := p.HandleNotification(ctx, c[0], c[1]); err != nil {
				t.Fatalf("%v: %v", c, err)
			}
		}
		if st.subs["u1"].Tier != domain.TierFree {
			t.Fatalf("no debía dar Premium: %+v", st.subs["u1"])
		}
	})
	t.Run("dada una suscripción ya registrada con otra referencia de persona, cuando llega el aviso, entonces no se da Premium", func(t *testing.T) {
		p, st, gw := setup()
		pa := gw.subscribe("plan-1", "pre-9", "authorized", &next)
		pa.ExternalReference = "otra-persona"
		st.subs["u1"].ProviderRef = "pre-9"
		_ = p.HandleNotification(ctx, "subscription_preapproval", "pre-9")
		if st.subs["u1"].Tier != domain.TierFree {
			t.Fatalf("%+v", st.subs["u1"])
		}
	})
	t.Run("dada una falla pasajera de Mercado Pago, cuando llega el aviso, entonces se devuelve error para que reintente", func(t *testing.T) {
		p, _, gw := setup()
		gw.failGet = domain.ErrPaymentUnavailable
		if err := p.HandleNotification(ctx, "subscription_preapproval", "pre-9"); err == nil {
			t.Fatal("esperaba error")
		}
	})
	t.Run("dado Premium vigente, cuando se cancela la suscripción en Mercado Pago, entonces conserva Premium hasta el fin del período pagado", func(t *testing.T) {
		p, st, gw := setup()
		gw.subscribe("plan-1", "pre-9", "authorized", &next)
		_ = p.Sync(ctx, "u1")
		gw.subs["pre-9"].Status = "cancelled"
		_ = p.Sync(ctx, "u1")
		s := st.subs["u1"]
		if s.Tier != domain.TierPremium || s.Status != domain.SubCancelled || !s.CurrentPeriodEnd.Equal(next) {
			t.Fatalf("%+v", s)
		}
		if tier, _ := p.svc.TierOf(ctx, "u1"); tier != domain.TierPremium {
			t.Fatal("debe seguir Premium hasta el fin del período")
		}
	})
}

func TestCancelAndRefresh(t *testing.T) {
	ctx := context.Background()
	next := now.AddDate(0, 0, 20)
	t.Run("dado Premium vigente, cuando se da de baja, entonces se cancela en Mercado Pago y queda cancelada con lo pagado vigente", func(t *testing.T) {
		p, st, gw := newPayments(&domain.Subscription{UserID: "u1", Tier: domain.TierPremium, Status: domain.SubActive, Provider: Provider, ProviderRef: "pre-9", CurrentPeriodEnd: &next})
		gw.subs["pre-9"] = &Preapproval{ID: "pre-9", Status: "authorized"}
		if err := p.Cancel(ctx, "u1"); err != nil || len(gw.cancel) != 1 || st.subs["u1"].Status != domain.SubCancelled {
			t.Fatalf("%v %+v", err, st.subs["u1"])
		}
		if tier, _ := p.svc.TierOf(ctx, "u1"); tier != domain.TierPremium {
			t.Fatal("debe seguir Premium hasta el fin del período")
		}
	})
	t.Run("dado un pago pendiente, cuando se da de baja, entonces se descarta el intento", func(t *testing.T) {
		p, st, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		if err := p.Cancel(ctx, "u1"); err != nil || len(gw.cancel) != 0 || st.subs["u1"].ProviderRef != "" {
			t.Fatalf("%v %+v", err, st.subs["u1"])
		}
	})
	t.Run("dada una cuenta gratis sin pagos, cuando se da de baja, entonces no pasa nada", func(t *testing.T) {
		p, _, gw := newPayments()
		if err := p.Cancel(ctx, "u1"); err != nil || len(gw.cancel) != 0 {
			t.Fatalf("%v", err)
		}
	})
	t.Run("dado un pago pendiente que se confirmó, cuando se pide el estado, entonces se actualiza solo", func(t *testing.T) {
		p, st, gw := newPayments()
		_, _ = p.Checkout(ctx, ana)
		n := now.AddDate(0, 1, 0)
		gw.subscribe("plan-1", "pre-9", "authorized", &n)
		p.RefreshIfNeeded(ctx, "u1")
		if st.subs["u1"].Tier != domain.TierPremium {
			t.Fatalf("%+v", st.subs["u1"])
		}
	})
}
