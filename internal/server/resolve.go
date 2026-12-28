package server

import (
	"context"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// resolveOutput is the JSON payload the `signal` command's `resolve` op
// returns: the node's name, its direct-link candidates, its inner SSH host key,
// and the diagnostic metadata `tunn ping` reports (NAT class, holding-edge
// region, served stream kinds). Candidates is never null in the output — a node
// reporting none encodes an empty list — so the caller always parses a list. It
// is proto.ResolveInfo so the caller decodes exactly what the server wrote.
type resolveOutput = proto.ResolveInfo

// resolveInfo builds the metadata a `signal` `resolve` op answers with for arg:
// the node's name, direct-link candidates, inner SSH host key and diagnostic
// metadata. It authorizes the caller with the same Mesh.Resolve check
// `direct-tcpip` uses.
func (s *Server) resolveInfo(ctx context.Context, key, arg string) (resolveOutput, error) {
	name, host, err := resolveTarget(arg)
	if err != nil {
		s.metrics.IncSignal("resolve", signalErrorResult(err))
		return resolveOutput{}, err
	}
	t, err := s.wakeOffline(ctx, key, host)
	if err != nil {
		s.metrics.IncSignal("resolve", signalErrorResult(err))
		return resolveOutput{}, err
	}
	s.metrics.IncSignal("resolve", "ok")
	cands := t.Candidates()
	if cands == nil {
		cands = []link.Candidate{}
	}
	out := resolveOutput{
		Name:       name,
		Candidates: cands,
		HostKey:    t.HostKey(),
		NAT:        t.NAT(),
		Region:     t.Region(),
		Streams:    t.Streams(),
		CallerFP:   store.KeyFingerprint(key),
	}
	return out, nil
}

// resolveTarget validates a resolve argument with mesh.ParseTarget and returns
// the canonical node name and `<name>.tunn` target host Mesh.Resolve expects.
func resolveTarget(arg string) (name, host string, err error) {
	name, err = mesh.ParseTarget(arg)
	if err != nil {
		return "", "", err
	}
	return name, mesh.TargetHost(name), nil
}
