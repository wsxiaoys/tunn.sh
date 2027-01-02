package muxer

import (
	"context"
	"testing"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func TestNewTabReturnsCreatedIDsAcrossMuxers(t *testing.T) {
	ctx := context.Background()

	t.Run("herdr", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "herdr" && len(args) >= 2 && args[0] == "tab" && args[1] == "create" {
				return []byte(`{"result":{"root_pane":{"pane_id":"w1:p9","terminal_id":"term_9"}}}`), nil
			}
			return nil, nil
		})
		id, err := (herdrMuxer{}).NewTab(ctx, Query{Shell: "herdr"}, NewTabOpts{})
		if err != nil || id != "w1:p9" {
			t.Fatalf("herdr NewTab = (%q, %v), want (w1:p9, nil)", id, err)
		}
	})

	t.Run("tmux", func(t *testing.T) {
		prev := runContextDir
		runContextDir = func(_ context.Context, _ string, name string, args ...string) ([]byte, error) {
			return []byte("@7\n"), nil
		}
		t.Cleanup(func() { runContextDir = prev })
		id, err := (tmuxMuxer{}).NewTab(ctx, Query{Shell: "tmux new -A -s tunn"}, NewTabOpts{})
		if err != nil || id != "@7" {
			t.Fatalf("tmux NewTab = (%q, %v), want (@7, nil)", id, err)
		}
	})

	t.Run("tuios", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "tuios" && len(args) > 0 && args[0] == "list-windows" {
				return []byte(`{"windows":[{"window_id":"w-old","focused":false},{"window_id":"w-new","focused":true}]}`), nil
			}
			return nil, nil
		})
		id, err := (tuiosMuxer{}).NewTab(ctx, Query{Shell: "tuios attach work"}, NewTabOpts{})
		if err != nil || id != "w-new" {
			t.Fatalf("tuios NewTab = (%q, %v), want (w-new, nil)", id, err)
		}
	})
}

func TestTabsPopulateDimensionsAcrossMuxers(t *testing.T) {
	ctx := context.Background()

	t.Run("tuios", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte(`{"windows":[{"window_id":"w1","display_name":"sh","workspace":1,"focused":true,"width":140,"height":44}]}`), nil
		})
		tabs, _, err := (tuiosMuxer{}).Tabs(ctx, Query{Shell: "tuios attach"})
		if err != nil || len(tabs) != 1 || tabs[0].Cols != 140 || tabs[0].Rows != 44 {
			t.Fatalf("tuios Tabs = (%+v, %v), want 140x44", tabs, err)
		}
	})

	t.Run("hc", func(t *testing.T) {
		srv := muxertest.StartFakeHCServer(t, muxertest.HCTerminal{
			Address: "t1",
			Argv:    []string{"sh"},
			State:   "live",
			Cols:    160,
			Rows:    50,
			Labels:  map[string]string{"herdr.space": "sp1"},
		})
		t.Cleanup(Close)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"})
		if err != nil || len(tabs) != 1 || tabs[0].Cols != 160 || tabs[0].Rows != 50 {
			t.Fatalf("hc Tabs = (%+v, %v), want 160x50", tabs, err)
		}
	})

	t.Run("zellij_bounding_box", func(t *testing.T) {
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			return []byte(`[
				{"tab_id":1,"tab_name":"work","is_focused":true,"pane_x":0,"pane_y":0,"pane_columns":80,"pane_rows":40},
				{"tab_id":1,"tab_name":"work","is_focused":false,"pane_x":80,"pane_y":0,"pane_columns":60,"pane_rows":45}
			]`), nil
		})
		tabs, _, err := (zellijMuxer{}).Tabs(ctx, Query{Shell: "zellij attach -c tunn"})
		if err != nil || len(tabs) != 1 || tabs[0].Cols != 140 || tabs[0].Rows != 45 {
			t.Fatalf("zellij Tabs = (%+v, %v), want 140x45", tabs, err)
		}
	})
}
