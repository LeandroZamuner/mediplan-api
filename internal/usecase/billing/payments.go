package billing

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/lea/mediplan-api/internal/domain"
)

// Provider identifica al medio de pago en la tabla de suscripciones.
const Provider = "mercadopago"

// planRefPrefix marca, en provider_ref, un pago que todavía no se concretó: lo que se guarda es el plan de suscripción
// creado para esa persona. Cuando Mercado Pago avisa que alguien se suscribió a ese plan, la referencia pasa a ser el
// id de la suscripción real.
const planRefPrefix = "plan:"

// Estados de una suscripción en Mercado Pago que nos importan.
const (
	mpAuthorized = "authorized"
	mpPending    = "pending"
	mpCancelled  = "cancelled"
	mpPaused     = "paused"
)

// Preapproval es la suscripción tal como la ve el medio de pago.
type Preapproval struct {
	ID                string
	PlanID            string // plan al que pertenece (si se suscribió desde el enlace de un plan)
	Status            string
	ExternalReference string
	AmountARS         float64
	NextPaymentDate   *time.Time
}

// Plan es el "molde" de suscripción de Mercado Pago: tiene un enlace de pago (InitPoint) al que se manda a la persona.
type Plan struct {
	ID        string
	InitPoint string
	AmountARS float64
	Active    bool
}

type PlanParams struct {
	Reason    string
	AmountARS int
	BackURL   string
}

// Gateway es el puerto hacia Mercado Pago.
type Gateway interface {
	CreatePlan(ctx context.Context, p PlanParams) (*Plan, error)
	GetPlan(ctx context.Context, id string) (*Plan, error) // domain.ErrNotFound si no existe
	// SubscriptionOfPlan devuelve la suscripción creada desde el plan (la autorizada si hay varias); nil si nadie se suscribió.
	SubscriptionOfPlan(ctx context.Context, planID string) (*Preapproval, error)
	Get(ctx context.Context, id string) (*Preapproval, error) // domain.ErrNotFound si no existe
	// AuthorizedPaymentSubscription devuelve el id de la suscripción a la que pertenece un cobro autorizado.
	AuthorizedPaymentSubscription(ctx context.Context, paymentID string) (string, error)
	Cancel(ctx context.Context, id string) error
}

type Store interface {
	ByUser(ctx context.Context, userID string) (*domain.Subscription, error)
	ByProviderRef(ctx context.Context, provider, ref string) (*domain.Subscription, error)
	Upsert(ctx context.Context, s *domain.Subscription) error
}

type PaymentsConfig struct {
	PriceARS int
	BackURL  string // adónde vuelve la persona después de pagar (https)
}

// Payments cobra la suscripción Premium con Mercado Pago. Premium se activa SOLO cuando Mercado Pago confirma
// la suscripción como autorizada: la API nunca confía en lo que dice el aviso, siempre lo consulta de nuevo.
//
// Cómo sabe quién pagó: por cada intento de compra se crea un plan de Mercado Pago propio de esa persona y se guarda
// la relación. La persona va directo al enlace del plan (sin escribir ningún correo) y, cuando alguien se suscribe a
// ese plan, esa suscripción es la suya.
type Payments struct {
	svc   *Service
	store Store
	gw    Gateway
	cfg   PaymentsConfig
	now   func() time.Time

	mu       sync.Mutex
	lastSync map[string]time.Time
}

func NewPayments(svc *Service, store Store, gw Gateway, cfg PaymentsConfig) *Payments {
	return &Payments{svc: svc, store: store, gw: gw, cfg: cfg, now: time.Now, lastSync: map[string]time.Time{}}
}

func (p *Payments) PriceARS() int { return p.cfg.PriceARS }

func isPlanRef(ref string) bool { return strings.HasPrefix(ref, planRefPrefix) }

// Checkout prepara el pago y devuelve el enlace de Mercado Pago al que mandar a la persona.
func (p *Payments) Checkout(ctx context.Context, user *domain.User) (string, error) {
	sub, err := p.store.ByUser(ctx, user.ID)
	if err != nil && err != domain.ErrNotFound {
		return "", err
	}
	if sub != nil {
		if p.svc.effective(sub) == domain.TierPremium {
			return "", domain.ErrAlreadyPremium
		}
		// Si ya había empezado: se reutiliza el enlace mientras no se haya pagado (no se acumulan planes).
		if sub.Provider == Provider && isPlanRef(sub.ProviderRef) {
			planID := strings.TrimPrefix(sub.ProviderRef, planRefPrefix)
			if pa, err := p.gw.SubscriptionOfPlan(ctx, planID); err == nil && pa != nil && pa.Status == mpAuthorized {
				if err := p.adopt(ctx, sub, pa); err != nil { // pagó y todavía no lo habíamos registrado
					return "", err
				}
				return "", domain.ErrAlreadyPremium
			}
			if plan, err := p.gw.GetPlan(ctx, planID); err == nil && plan.Active && plan.InitPoint != "" && int(plan.AmountARS) == p.cfg.PriceARS {
				return plan.InitPoint, nil
			}
		}
	}
	plan, err := p.gw.CreatePlan(ctx, PlanParams{Reason: "MediPlan Premium", AmountARS: p.cfg.PriceARS, BackURL: p.cfg.BackURL})
	if err != nil {
		return "", err
	}
	if plan.ID == "" || plan.InitPoint == "" {
		return "", domain.ErrPaymentUnavailable
	}
	// Queda guardado como pendiente: sigue siendo gratis hasta que el pago se confirme.
	if err := p.store.Upsert(ctx, &domain.Subscription{UserID: user.ID, Tier: domain.TierFree, Status: domain.SubActive, Provider: Provider, ProviderRef: planRefPrefix + plan.ID}); err != nil {
		return "", err
	}
	return plan.InitPoint, nil
}

// Sync consulta a Mercado Pago el estado del pago o la suscripción del usuario y lo refleja (al volver de pagar).
func (p *Payments) Sync(ctx context.Context, userID string) error {
	sub, err := p.store.ByUser(ctx, userID)
	if err == domain.ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if sub.Provider != Provider || sub.ProviderRef == "" {
		return nil
	}
	p.mu.Lock()
	p.lastSync[userID] = p.now()
	p.mu.Unlock()
	if isPlanRef(sub.ProviderRef) {
		pa, err := p.gw.SubscriptionOfPlan(ctx, strings.TrimPrefix(sub.ProviderRef, planRefPrefix))
		if err != nil || pa == nil {
			return err // nadie se suscribió todavía
		}
		return p.adopt(ctx, sub, pa)
	}
	pa, err := p.gw.Get(ctx, sub.ProviderRef)
	if err != nil {
		return err
	}
	return p.apply(ctx, sub, pa)
}

// RefreshIfNeeded actualiza desde Mercado Pago cuando hay algo pendiente de confirmar o el período está por vencer
// (por si el aviso no llegó). Es silencioso y limitado a una consulta cada 20 segundos por usuario.
func (p *Payments) RefreshIfNeeded(ctx context.Context, userID string) {
	sub, err := p.store.ByUser(ctx, userID)
	if err != nil || sub.Provider != Provider || sub.ProviderRef == "" {
		return
	}
	need := sub.Tier != domain.TierPremium // pendiente de pago
	if sub.Tier == domain.TierPremium && sub.Status == domain.SubActive {
		need = sub.CurrentPeriodEnd == nil || p.now().After(sub.CurrentPeriodEnd.Add(-24*time.Hour))
	}
	if !need {
		return
	}
	p.mu.Lock()
	recent := p.now().Sub(p.lastSync[userID]) < 20*time.Second
	p.mu.Unlock()
	if recent {
		return
	}
	if err := p.Sync(ctx, userID); err != nil {
		log.Printf("pagos: no se pudo actualizar la suscripción de %s: %v", userID, err)
	}
}

// Cancel da de baja la renovación: sigue siendo Premium hasta el fin del período ya pagado.
func (p *Payments) Cancel(ctx context.Context, userID string) error {
	sub, err := p.store.ByUser(ctx, userID)
	if err == domain.ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if sub.Provider != Provider || sub.ProviderRef == "" {
		return nil
	}
	if isPlanRef(sub.ProviderRef) {
		// Todavía no pagó: no hay nada que cancelar en Mercado Pago, solo se descarta el intento.
		sub.ProviderRef = ""
		return p.store.Upsert(ctx, sub)
	}
	if err := p.gw.Cancel(ctx, sub.ProviderRef); err != nil {
		return err
	}
	if sub.Tier == domain.TierPremium {
		sub.Status = domain.SubCancelled
	} else {
		sub.ProviderRef = ""
	}
	return p.store.Upsert(ctx, sub)
}

// HandleNotification procesa un aviso de Mercado Pago. Lo que dice el aviso no se usa: solo sirve para saber qué
// consultar. Devuelve error solo en fallas pasajeras (para que Mercado Pago reintente).
func (p *Payments) HandleNotification(ctx context.Context, topic, id string) error {
	if id == "" {
		return nil
	}
	subID := ""
	switch topic {
	case "subscription_preapproval":
		subID = id
	case "subscription_authorized_payment":
		var err error
		if subID, err = p.gw.AuthorizedPaymentSubscription(ctx, id); err != nil {
			if err == domain.ErrNotFound {
				return nil
			}
			return err
		}
	default:
		return nil // otros temas no cambian el nivel
	}
	pa, err := p.gw.Get(ctx, subID)
	if err == domain.ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	// ¿Es una suscripción que ya tenemos registrada?
	sub, err := p.store.ByProviderRef(ctx, Provider, pa.ID)
	if err == nil {
		if pa.ExternalReference != "" && pa.ExternalReference != sub.UserID {
			return nil // no coincide con la persona: se ignora
		}
		return p.apply(ctx, sub, pa)
	}
	if err != domain.ErrNotFound {
		return err
	}
	// Si no, ¿se suscribió desde el plan de alguna persona?
	if pa.PlanID == "" {
		return nil // no es una suscripción nuestra
	}
	sub, err = p.store.ByProviderRef(ctx, Provider, planRefPrefix+pa.PlanID)
	if err == domain.ErrNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	return p.adopt(ctx, sub, pa)
}

// adopt une la suscripción real de Mercado Pago con la persona dueña del plan y aplica su estado.
func (p *Payments) adopt(ctx context.Context, sub *domain.Subscription, pa *Preapproval) error {
	if isPlanRef(sub.ProviderRef) {
		sub.ProviderRef = pa.ID
		if pa.Status == mpPending { // todavía sin pagar: se guarda la unión igual para seguirla
			return p.store.Upsert(ctx, sub)
		}
		sub.Tier, sub.Status = domain.TierFree, domain.SubActive
		return p.apply(ctx, sub, pa)
	}
	return p.apply(ctx, sub, pa)
}

// apply traduce el estado de Mercado Pago al nivel de la cuenta.
func (p *Payments) apply(ctx context.Context, sub *domain.Subscription, pa *Preapproval) error {
	before := *sub
	switch pa.Status {
	case mpAuthorized:
		sub.Tier, sub.Status = domain.TierPremium, domain.SubActive
		switch {
		case pa.NextPaymentDate != nil:
			sub.CurrentPeriodEnd = pa.NextPaymentDate
		case sub.CurrentPeriodEnd == nil:
			end := p.now().AddDate(0, 1, 0)
			sub.CurrentPeriodEnd = &end
		}
	case mpCancelled, mpPaused:
		if sub.Tier == domain.TierPremium {
			sub.Status = domain.SubCancelled // conserva lo ya pagado hasta CurrentPeriodEnd
		}
	}
	if sub.ProviderRef == before.ProviderRef && sub.Tier == before.Tier && sub.Status == before.Status && equalTime(sub.CurrentPeriodEnd, before.CurrentPeriodEnd) {
		return nil
	}
	return p.store.Upsert(ctx, sub)
}

func equalTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
