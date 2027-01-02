//go:build cgo

package main

import "testing"

// TestCGoStringAndExportsAcceptNil verifies that cGoString(nil) returns "" and
// calling C exports with nil *C.char pointers returns cleanly instead of
// dereferencing NULL.
func TestCGoStringAndExportsAcceptNil(t *testing.T) {
	t.Parallel()
	if got := cGoString(nil); got != "" {
		t.Fatalf("cGoString(nil) = %q, want empty string", got)
	}
	for name, call := range map[string]func() string{
		"tunn_ssh_connect": func() string {
			p := tunn_ssh_connect(nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_exec": func() string {
			p := tunn_ssh_exec(0, nil, 0)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_ctrl_open": func() string {
			p := tunn_ssh_ctrl_open(0, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_unix_http": func() string {
			p := tunn_ssh_unix_http(0, nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_pty_request": func() string {
			p := tunn_ssh_pty_request(0, nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_sftp_open": func() string {
			p := tunn_ssh_sftp_open(0)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_sftp_op": func() string {
			p := tunn_ssh_sftp_op(0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ssh_sftp_transfer": func() string {
			p := tunn_ssh_sftp_transfer(0, nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_ping": func() string { p := tunn_ping(nil, nil, nil, nil); defer tunn_dial_free(p); return cGoString(p) },
		"tunn_socks_start": func() string {
			p := tunn_socks_start(nil, nil, nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_socks_update_nodes": func() string { p := tunn_socks_update_nodes(nil, nil); defer tunn_dial_free(p); return cGoString(p) },
		"tunn_socks_set_rewrite_hosts": func() string {
			p := tunn_socks_set_rewrite_hosts(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_socks_set_exit_route": func() string {
			p := tunn_socks_set_exit_route(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_socks_reset":  func() string { p := tunn_socks_reset(nil); defer tunn_dial_free(p); return cGoString(p) },
		"tunn_socks_resume": func() string { p := tunn_socks_resume(nil); defer tunn_dial_free(p); return cGoString(p) },
		"tunn_room_info":    func() string { p := tunn_room_info(nil, nil, nil); defer tunn_dial_free(p); return cGoString(p) },
		"tunn_room_watch_start": func() string {
			p := tunn_room_watch_start(nil, nil, nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_pair_start": func() string {
			p := tunn_pair_start(nil, nil, nil, 0, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_relay_exec": func() string {
			p := tunn_relay_exec(nil, nil, nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_debug_log_configure": func() string {
			p := tunn_debug_log_configure(nil, 0)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_debug_log_clear": func() string {
			p := tunn_debug_log_clear()
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_open_room_agents_blob": func() string {
			p := tunn_open_room_agents_blob(nil, nil, nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_network_config": func() string {
			p := tunn_tun_network_config()
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_start_json": func() string {
			p := tunn_tun_start_json(0, nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_stop": func() string {
			p := tunn_tun_stop(nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_update_nodes": func() string {
			p := tunn_tun_update_nodes(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_set_exit": func() string {
			p := tunn_tun_set_exit(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_set_route_policy": func() string {
			p := tunn_tun_set_route_policy(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_set_rewrite_hosts": func() string {
			p := tunn_tun_set_rewrite_hosts(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_set_upstream_dns": func() string {
			p := tunn_tun_set_upstream_dns(nil, nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_set_default_interface": func() string {
			p := tunn_tun_set_default_interface(nil, 0)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_notify_network_change": func() string {
			p := tunn_tun_notify_network_change(nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
		"tunn_tun_status": func() string {
			p := tunn_tun_status(nil)
			defer tunn_dial_free(p)
			return cGoString(p)
		},
	} {
		if call() == "" {
			t.Errorf("%s returned empty JSON reply", name)
		}
	}
	if rc := tunn_ssh_write(0, nil, 0); rc != -1 {
		t.Fatalf("tunn_ssh_write(0, nil, 0) = %d, want -1", rc)
	}
	if rc := tunn_ssh_write(1, nil, -1); rc != -1 {
		t.Fatalf("tunn_ssh_write(1, nil, -1) = %d, want -1", rc)
	}
	if rc := tunn_ssh_write(1, nil, 4); rc != -1 {
		t.Fatalf("tunn_ssh_write(1, nil, 4) = %d, want -1", rc)
	}
	if rc := tunn_ssh_resize(0, 80, 24, 0, 0); rc != -1 {
		t.Fatalf("tunn_ssh_resize(0, 80, 24, 0, 0) = %d, want -1", rc)
	}
	if rc := tunn_ssh_resize(1, -1, 24, 0, 0); rc != -1 {
		t.Fatalf("tunn_ssh_resize(1, -1, 24, 0, 0) = %d, want -1", rc)
	}
	if rc := tunn_ssh_ctrl_write(0, nil, 0); rc != -1 {
		t.Fatalf("tunn_ssh_ctrl_write(0, nil, 0) = %d, want -1", rc)
	}
	if rc := tunn_ssh_ctrl_write(1, nil, -1); rc != -1 {
		t.Fatalf("tunn_ssh_ctrl_write(1, nil, -1) = %d, want -1", rc)
	}
	if rc := tunn_ssh_ctrl_write(1, nil, 4); rc != -1 {
		t.Fatalf("tunn_ssh_ctrl_write(1, nil, 4) = %d, want -1", rc)
	}
	tunn_ssh_probe(0)
	tunn_ssh_close(0)
	tunn_ssh_ctrl_close(0)
	tunn_ssh_sftp_close(0)
	tunn_ssh_sftp_cancel(0)
	tunn_socks_stop(nil)
	tunn_room_watch_stop(nil)
	tunn_pair_stop(nil)
	tunn_tun_set_protect_callback(nil)
	tunn_tun_set_status_callback(nil)
	tunn_set_hardware_signer_callback(nil)
	tunn_set_hardware_ecdh_callback(nil)
	tunn_dial_free(nil)
}
