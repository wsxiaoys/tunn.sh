package device

import (
	"context"
	"encoding/json"
	"fmt"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// RelayStream drives a streamed SignalOpRelay request via stream, decoding each
// proto.SignalResp frame into a link.RelayResp, delivering streamed offers to
// onOffer, and returning the terminal response along with whether any offers
// were observed before an error or completion.
func RelayStream(
	stream func(onFrame func(proto.SignalResp) bool) error,
	onOffer func(link.RelayOffer) bool,
) (term link.RelayResp, emitted bool, err error) {
	var (
		appErr  error
		stopped bool
	)
	streamErr := stream(func(resp proto.SignalResp) bool {
		if !resp.OK {
			appErr = link.NewSignalError(resp.Code, resp.Error)
			return false
		}
		var frame link.RelayResp
		if err := json.Unmarshal(resp.Payload, &frame); err != nil {
			appErr = fmt.Errorf("relay: %w", err)
			return false
		}
		if len(frame.Relays) > 0 {
			emitted = true
			if onOffer != nil {
				for _, off := range frame.Relays {
					if !onOffer(off) {
						stopped = true
						return false
					}
				}
			}
		}
		if !resp.More {
			term = frame
		}
		return true
	})
	if appErr != nil {
		return link.RelayResp{}, emitted, appErr
	}
	if streamErr != nil {
		return link.RelayResp{}, emitted, streamErr
	}
	if stopped {
		return link.RelayResp{OK: true}, emitted, nil
	}
	return term, emitted, nil
}

// AggregateRelayOffers collects all streamed offers from streamFn into a single
// link.RelayResp.
func AggregateRelayOffers(
	ctx context.Context,
	req link.RelayReq,
	streamFn func(context.Context, link.RelayReq, func(link.RelayOffer) bool) (link.RelayResp, error),
) (link.RelayResp, error) {
	var offers []link.RelayOffer
	term, err := streamFn(ctx, req, func(off link.RelayOffer) bool {
		offers = append(offers, off)
		return true
	})
	if err != nil {
		return link.RelayResp{}, err
	}
	if len(offers) > 0 {
		term.OK = true
		term.Relays = offers
	}
	return term, nil
}

// DecodePunchResp decodes a SignalOpPunch proto.SignalResp into link.PunchResp,
// mapping !resp.OK to link.NewSignalError.
func DecodePunchResp(resp proto.SignalResp) (link.PunchResp, error) {
	if !resp.OK {
		return link.PunchResp{}, link.NewSignalError(resp.Code, resp.Error)
	}
	var out link.PunchResp
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return out, err
	}
	return out, nil
}
