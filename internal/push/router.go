package push

import (
	"context"
	"fmt"
	"slices"

	"tunn.sh/internal/proto"
)

// Router dispatches sealed alert pushes and dismissals by endpoint platform
// ("ios" -> APNs, "android" -> FCM).
type Router struct {
	providers map[string]Provider
}

// NewRouter constructs a Router from a map of platform names to Providers.
// Nil entries are ignored.
func NewRouter(providers map[string]Provider) *Router {
	m := make(map[string]Provider, len(providers))
	for platform, prov := range providers {
		if prov != nil {
			m[platform] = prov
		}
	}
	return &Router{providers: m}
}

func (r *Router) providerFor(platform string) (Provider, error) {
	if platform == "" {
		platform = "ios"
	}
	if r == nil {
		return nil, fmt.Errorf("push: no provider configured for platform %q", platform)
	}
	prov, ok := r.providers[platform]
	if !ok || prov == nil {
		return nil, fmt.Errorf("push: no provider configured for platform %q", platform)
	}
	return prov, nil
}

// Push dispatches to the provider configured for ep.Platform. An empty
// ep.Platform defaults to "ios" for backwards compatibility. If no provider is
// configured for the platform, Push returns a non-ErrBadToken error so valid
// device tokens are never pruned.
func (r *Router) Push(ctx context.Context, ep Endpoint, env *proto.AlertEnvelope) error {
	prov, err := r.providerFor(ep.Platform)
	if err != nil {
		return err
	}
	return prov.Push(ctx, ep, env)
}

// Dismiss dispatches to the provider configured for ep.Platform. An empty
// ep.Platform defaults to "ios" for backwards compatibility. If no provider is
// configured for the platform, Dismiss returns a non-ErrBadToken error so valid
// device tokens are never pruned.
func (r *Router) Dismiss(ctx context.Context, ep Endpoint, d *proto.AlertDismiss) error {
	prov, err := r.providerFor(ep.Platform)
	if err != nil {
		return err
	}
	return prov.Dismiss(ctx, ep, d)
}

// PushLive dispatches to the provider configured for ep.Platform. An empty
// ep.Platform defaults to "ios". If no provider is configured for the platform,
// PushLive returns a non-ErrBadToken error so valid tokens are never pruned.
func (r *Router) PushLive(ctx context.Context, ep Endpoint, summary LiveSummary) error {
	prov, err := r.providerFor(ep.Platform)
	if err != nil {
		return err
	}
	return prov.PushLive(ctx, ep, summary)
}

// Platforms returns the sorted list of platforms configured on r.
func (r *Router) Platforms() []string {
	if r == nil || len(r.providers) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.providers))
	for p := range r.providers {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// NewFromEnv loads all configured push providers (APNs and/or FCM) from
// operator environment variables. If neither is configured, it returns a real
// nil Provider and nil error so self-hosted relays run with push disabled.
func NewFromEnv() (Provider, error) {
	apnsProv, err := NewAPNsFromEnv()
	if err != nil {
		return nil, err
	}
	fcmProv, err := NewFCMFromEnv()
	if err != nil {
		return nil, err
	}
	if apnsProv == nil && fcmProv == nil {
		return nil, nil
	}
	providers := make(map[string]Provider, 2)
	if apnsProv != nil {
		providers["ios"] = apnsProv
	}
	if fcmProv != nil {
		providers["android"] = fcmProv
	}
	return NewRouter(providers), nil
}
