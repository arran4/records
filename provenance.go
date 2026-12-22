package records

import (
	"context"
	"strings"

	"github.com/arran4/records/internal/domain"
)

type provenanceContextKeyType struct{}

var provenanceContextKey = provenanceContextKeyType{}

// WithProvenance attaches server-observed channel/client provenance to ctx.
// Never pass untrusted client-supplied actor identity in this struct.
func WithProvenance(ctx context.Context, p domain.Provenance) context.Context {
	p.Channel = strings.TrimSpace(p.Channel)
	p.ClientName = strings.TrimSpace(p.ClientName)
	return context.WithValue(ctx, provenanceContextKey, p)
}

// ProvenanceFromContext returns the server-observed provenance stored in ctx, if any.
func ProvenanceFromContext(ctx context.Context) (domain.Provenance, bool) {
	if ctx == nil {
		return domain.Provenance{}, false
	}
	p, ok := ctx.Value(provenanceContextKey).(domain.Provenance)
	return p, ok && p.Channel != ""
}

func extractEventProvenance(ev domain.CaseEvent, fallbackChannel string) *domain.Provenance {
	p := &domain.Provenance{
		Channel:    fallbackChannel,
		ActorID:    ev.ActorID,
		ActorKind:  ev.ActorKind,
		ActorName:  ev.ActorName,
		ObservedAt: ev.CreatedAt,
	}
	if p.Channel == "" {
		p.Channel = "unknown"
	}
	if ev.Payload != nil {
		if pm, ok := ev.Payload["provenance"].(map[string]any); ok {
			if ch, ok := pm["channel"].(string); ok && strings.TrimSpace(ch) != "" {
				p.Channel = strings.TrimSpace(ch)
			}
			if cn, ok := pm["client_name"].(string); ok && strings.TrimSpace(cn) != "" {
				p.ClientName = strings.TrimSpace(cn)
			}
		}
		if sm, ok := ev.Payload["self_reported_model"].(string); ok && strings.TrimSpace(sm) != "" {
			p.SelfReportedModel = strings.TrimSpace(sm)
		} else if sm, ok := ev.Payload["model"].(string); ok && strings.TrimSpace(sm) != "" {
			p.SelfReportedModel = strings.TrimSpace(sm)
		}
	}
	return p
}
