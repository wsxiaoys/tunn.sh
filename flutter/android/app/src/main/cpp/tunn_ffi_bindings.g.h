/* GENERATED CODE - DO NOT MODIFY BY HAND
 *
 * Generated from cmd/libtunn/export.go by `make ffi-exports`
 * (`go generate ./cmd/libtunn`).
 */
#ifndef TUNN_FFI_BINDINGS_G_H
#define TUNN_FFI_BINDINGS_G_H

#include <dlfcn.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

typedef int (*tunn_protect_fd_fn)(int fd);
typedef void (*tunn_tun_status_cb_fn)(const char *id, const char *node, const char *status);
typedef int (*tunn_hardware_sign_fn)(
    const char *key_id,
    const uint8_t *payload,
    size_t payload_len,
    uint8_t *out_sig,
    size_t out_sig_cap,
    size_t *out_sig_len);
typedef int (*tunn_hardware_ecdh_fn)(
    const char *key_id,
    const uint8_t *peer_pub,
    size_t peer_pub_len,
    uint8_t *out_secret,
    size_t out_secret_cap,
    size_t *out_secret_len);

typedef char *(*tunn_debug_log_clear_fn)(void);
typedef char *(*tunn_debug_log_configure_fn)(const char *dir, int32_t enabled);
typedef void (*tunn_dial_free_fn)(char *c);
typedef char *(*tunn_ed25519_generate_fn)(const char *cRequest);
typedef char *(*tunn_netcheck_fn)(const char *cRelay);
typedef char *(*tunn_netiface_set_fn)(const char *cJSON);
typedef char *(*tunn_netiface_set_nat64_prefix_fn)(const char *cPrefix);
typedef char *(*tunn_open_room_agents_blob_fn)(
    const char *cBlobJSON,
    const char *cRoomID,
    const char *cHostKey,
    const char *cRecipientSeedB64);
typedef char *(*tunn_pair_start_fn)(
    const char *cLink,
    const char *cKey,
    const char *cLabel,
    int64_t port,
    void *dartAPI);
typedef void (*tunn_pair_stop_fn)(const char *cID);
typedef char *(*tunn_ping_fn)(
    const char *cRelay,
    const char *cTarget,
    const char *cKey,
    const char *cHostKey);
typedef char *(*tunn_relay_exec_fn)(
    const char *cRelay,
    const char *cKey,
    const char *cHostKey,
    const char *cCmd);
typedef char *(*tunn_relay_reset_fn)(void);
typedef char *(*tunn_room_info_fn)(const char *cRelay, const char *cKey, const char *cHostKey);
typedef char *(*tunn_room_watch_start_fn)(
    const char *cRelay,
    const char *cKey,
    const char *cHostKey,
    int64_t port,
    void *dartAPI);
typedef void (*tunn_room_watch_stop_fn)(const char *cID);
typedef void (*tunn_set_hardware_ecdh_callback_fn)(tunn_hardware_ecdh_fn fn);
typedef void (*tunn_set_hardware_signer_callback_fn)(tunn_hardware_sign_fn fn);
typedef char *(*tunn_socks_reset_fn)(const char *cAddr);
typedef char *(*tunn_socks_resume_fn)(const char *cAddr);
typedef char *(*tunn_socks_set_exit_fn)(const char *cAddr, const char *cNode);
typedef char *(*tunn_socks_set_exit_route_fn)(const char *cAddr, const char *cRoute);
typedef char *(*tunn_socks_set_rewrite_hosts_fn)(const char *cAddr, const char *cOriginsJSON);
typedef char *(*tunn_socks_start_fn)(
    const char *cRelay,
    const char *cKey,
    const char *cHostKey,
    const char *cNodesJSON);
typedef void (*tunn_socks_stop_fn)(const char *cAddr);
typedef char *(*tunn_socks_update_nodes_fn)(const char *cAddr, const char *cNodesJSON);
typedef void (*tunn_ssh_close_fn)(uint64_t cID);
typedef char *(*tunn_ssh_connect_fn)(const char *cReqJSON, int64_t cPortID, void *cDartAPI);
typedef void (*tunn_ssh_ctrl_close_fn)(uint64_t cCtrlID);
typedef char *(*tunn_ssh_ctrl_open_fn)(uint64_t cID, int64_t cPortID, void *cDartAPI);
typedef int32_t (*tunn_ssh_ctrl_write_fn)(uint64_t cCtrlID, const uint8_t *cData, int32_t cLen);
typedef char *(*tunn_ssh_exec_fn)(uint64_t cID, const char *cCmd, int32_t cTimeoutMs);
typedef void (*tunn_ssh_probe_fn)(uint64_t cID);
typedef char *(*tunn_ssh_pty_request_fn)(
    uint64_t cID,
    const char *cReqJSON,
    int64_t cDartPort,
    void *cDartAPI);
typedef int32_t (*tunn_ssh_resize_fn)(
    uint64_t cID,
    int32_t cCols,
    int32_t cRows,
    int32_t cPxW,
    int32_t cPxH);
typedef void (*tunn_ssh_sftp_cancel_fn)(uint64_t cTransferID);
typedef void (*tunn_ssh_sftp_close_fn)(uint64_t cSftpID);
typedef char *(*tunn_ssh_sftp_op_fn)(uint64_t cSftpID, const char *cOpJSON);
typedef char *(*tunn_ssh_sftp_open_fn)(uint64_t cSessID);
typedef char *(*tunn_ssh_sftp_transfer_fn)(
    uint64_t cSftpID,
    const char *cReqJSON,
    int64_t cPortID,
    void *cDartAPI);
typedef char *(*tunn_ssh_unix_http_fn)(
    uint64_t cID,
    const char *cReqJSON,
    int64_t cDartPort,
    void *cDartAPI);
typedef int32_t (*tunn_ssh_write_fn)(uint64_t cID, const uint8_t *cData, int32_t cLen);
typedef char *(*tunn_tun_network_config_fn)(void);
typedef char *(*tunn_tun_notify_network_change_fn)(const char *id);
typedef char *(*tunn_tun_set_default_interface_fn)(const char *id, unsigned int ifIndex);
typedef char *(*tunn_tun_set_exit_fn)(const char *id, const char *nodeName);
typedef void (*tunn_tun_set_protect_callback_fn)(tunn_protect_fd_fn fn);
typedef char *(*tunn_tun_set_rewrite_hosts_fn)(const char *id, const char *originsJSON);
typedef char *(*tunn_tun_set_route_policy_fn)(const char *id, const char *policy);
typedef void (*tunn_tun_set_status_callback_fn)(tunn_tun_status_cb_fn fn);
typedef char *(*tunn_tun_set_upstream_dns_fn)(const char *id, const char *upstreamDNS);
typedef char *(*tunn_tun_start_json_fn)(int fd, const char *keyPEM, const char *configJSON);
typedef char *(*tunn_tun_status_fn)(const char *id);
typedef char *(*tunn_tun_stop_fn)(const char *id);
typedef char *(*tunn_tun_update_nodes_fn)(const char *id, const char *nodesJSON);

typedef struct {
    tunn_debug_log_clear_fn tunn_debug_log_clear;
    tunn_debug_log_configure_fn tunn_debug_log_configure;
    tunn_dial_free_fn tunn_dial_free;
    tunn_ed25519_generate_fn tunn_ed25519_generate;
    tunn_netcheck_fn tunn_netcheck;
    tunn_netiface_set_fn tunn_netiface_set;
    tunn_netiface_set_nat64_prefix_fn tunn_netiface_set_nat64_prefix;
    tunn_open_room_agents_blob_fn tunn_open_room_agents_blob;
    tunn_pair_start_fn tunn_pair_start;
    tunn_pair_stop_fn tunn_pair_stop;
    tunn_ping_fn tunn_ping;
    tunn_relay_exec_fn tunn_relay_exec;
    tunn_relay_reset_fn tunn_relay_reset;
    tunn_room_info_fn tunn_room_info;
    tunn_room_watch_start_fn tunn_room_watch_start;
    tunn_room_watch_stop_fn tunn_room_watch_stop;
    tunn_set_hardware_ecdh_callback_fn tunn_set_hardware_ecdh_callback;
    tunn_set_hardware_signer_callback_fn tunn_set_hardware_signer_callback;
    tunn_socks_reset_fn tunn_socks_reset;
    tunn_socks_resume_fn tunn_socks_resume;
    tunn_socks_set_exit_fn tunn_socks_set_exit;
    tunn_socks_set_exit_route_fn tunn_socks_set_exit_route;
    tunn_socks_set_rewrite_hosts_fn tunn_socks_set_rewrite_hosts;
    tunn_socks_start_fn tunn_socks_start;
    tunn_socks_stop_fn tunn_socks_stop;
    tunn_socks_update_nodes_fn tunn_socks_update_nodes;
    tunn_ssh_close_fn tunn_ssh_close;
    tunn_ssh_connect_fn tunn_ssh_connect;
    tunn_ssh_ctrl_close_fn tunn_ssh_ctrl_close;
    tunn_ssh_ctrl_open_fn tunn_ssh_ctrl_open;
    tunn_ssh_ctrl_write_fn tunn_ssh_ctrl_write;
    tunn_ssh_exec_fn tunn_ssh_exec;
    tunn_ssh_probe_fn tunn_ssh_probe;
    tunn_ssh_pty_request_fn tunn_ssh_pty_request;
    tunn_ssh_resize_fn tunn_ssh_resize;
    tunn_ssh_sftp_cancel_fn tunn_ssh_sftp_cancel;
    tunn_ssh_sftp_close_fn tunn_ssh_sftp_close;
    tunn_ssh_sftp_op_fn tunn_ssh_sftp_op;
    tunn_ssh_sftp_open_fn tunn_ssh_sftp_open;
    tunn_ssh_sftp_transfer_fn tunn_ssh_sftp_transfer;
    tunn_ssh_unix_http_fn tunn_ssh_unix_http;
    tunn_ssh_write_fn tunn_ssh_write;
    tunn_tun_network_config_fn tunn_tun_network_config;
    tunn_tun_notify_network_change_fn tunn_tun_notify_network_change;
    tunn_tun_set_default_interface_fn tunn_tun_set_default_interface;
    tunn_tun_set_exit_fn tunn_tun_set_exit;
    tunn_tun_set_protect_callback_fn tunn_tun_set_protect_callback;
    tunn_tun_set_rewrite_hosts_fn tunn_tun_set_rewrite_hosts;
    tunn_tun_set_route_policy_fn tunn_tun_set_route_policy;
    tunn_tun_set_status_callback_fn tunn_tun_set_status_callback;
    tunn_tun_set_upstream_dns_fn tunn_tun_set_upstream_dns;
    tunn_tun_start_json_fn tunn_tun_start_json;
    tunn_tun_status_fn tunn_tun_status;
    tunn_tun_stop_fn tunn_tun_stop;
    tunn_tun_update_nodes_fn tunn_tun_update_nodes;
} tunn_ffi_bindings_t;

static inline bool tunn_ffi_resolve_all(void *handle, tunn_ffi_bindings_t *out) {
    if (handle == NULL || out == NULL) {
        return false;
    }
    out->tunn_debug_log_clear = (tunn_debug_log_clear_fn)dlsym(handle, "tunn_debug_log_clear");
    out->tunn_debug_log_configure = (tunn_debug_log_configure_fn)dlsym(handle, "tunn_debug_log_configure");
    out->tunn_dial_free = (tunn_dial_free_fn)dlsym(handle, "tunn_dial_free");
    out->tunn_ed25519_generate = (tunn_ed25519_generate_fn)dlsym(handle, "tunn_ed25519_generate");
    out->tunn_netcheck = (tunn_netcheck_fn)dlsym(handle, "tunn_netcheck");
    out->tunn_netiface_set = (tunn_netiface_set_fn)dlsym(handle, "tunn_netiface_set");
    out->tunn_netiface_set_nat64_prefix = (tunn_netiface_set_nat64_prefix_fn)dlsym(handle, "tunn_netiface_set_nat64_prefix");
    out->tunn_open_room_agents_blob = (tunn_open_room_agents_blob_fn)dlsym(handle, "tunn_open_room_agents_blob");
    out->tunn_pair_start = (tunn_pair_start_fn)dlsym(handle, "tunn_pair_start");
    out->tunn_pair_stop = (tunn_pair_stop_fn)dlsym(handle, "tunn_pair_stop");
    out->tunn_ping = (tunn_ping_fn)dlsym(handle, "tunn_ping");
    out->tunn_relay_exec = (tunn_relay_exec_fn)dlsym(handle, "tunn_relay_exec");
    out->tunn_relay_reset = (tunn_relay_reset_fn)dlsym(handle, "tunn_relay_reset");
    out->tunn_room_info = (tunn_room_info_fn)dlsym(handle, "tunn_room_info");
    out->tunn_room_watch_start = (tunn_room_watch_start_fn)dlsym(handle, "tunn_room_watch_start");
    out->tunn_room_watch_stop = (tunn_room_watch_stop_fn)dlsym(handle, "tunn_room_watch_stop");
    out->tunn_set_hardware_ecdh_callback = (tunn_set_hardware_ecdh_callback_fn)dlsym(handle, "tunn_set_hardware_ecdh_callback");
    out->tunn_set_hardware_signer_callback = (tunn_set_hardware_signer_callback_fn)dlsym(handle, "tunn_set_hardware_signer_callback");
    out->tunn_socks_reset = (tunn_socks_reset_fn)dlsym(handle, "tunn_socks_reset");
    out->tunn_socks_resume = (tunn_socks_resume_fn)dlsym(handle, "tunn_socks_resume");
    out->tunn_socks_set_exit = (tunn_socks_set_exit_fn)dlsym(handle, "tunn_socks_set_exit");
    out->tunn_socks_set_exit_route = (tunn_socks_set_exit_route_fn)dlsym(handle, "tunn_socks_set_exit_route");
    out->tunn_socks_set_rewrite_hosts = (tunn_socks_set_rewrite_hosts_fn)dlsym(handle, "tunn_socks_set_rewrite_hosts");
    out->tunn_socks_start = (tunn_socks_start_fn)dlsym(handle, "tunn_socks_start");
    out->tunn_socks_stop = (tunn_socks_stop_fn)dlsym(handle, "tunn_socks_stop");
    out->tunn_socks_update_nodes = (tunn_socks_update_nodes_fn)dlsym(handle, "tunn_socks_update_nodes");
    out->tunn_ssh_close = (tunn_ssh_close_fn)dlsym(handle, "tunn_ssh_close");
    out->tunn_ssh_connect = (tunn_ssh_connect_fn)dlsym(handle, "tunn_ssh_connect");
    out->tunn_ssh_ctrl_close = (tunn_ssh_ctrl_close_fn)dlsym(handle, "tunn_ssh_ctrl_close");
    out->tunn_ssh_ctrl_open = (tunn_ssh_ctrl_open_fn)dlsym(handle, "tunn_ssh_ctrl_open");
    out->tunn_ssh_ctrl_write = (tunn_ssh_ctrl_write_fn)dlsym(handle, "tunn_ssh_ctrl_write");
    out->tunn_ssh_exec = (tunn_ssh_exec_fn)dlsym(handle, "tunn_ssh_exec");
    out->tunn_ssh_probe = (tunn_ssh_probe_fn)dlsym(handle, "tunn_ssh_probe");
    out->tunn_ssh_pty_request = (tunn_ssh_pty_request_fn)dlsym(handle, "tunn_ssh_pty_request");
    out->tunn_ssh_resize = (tunn_ssh_resize_fn)dlsym(handle, "tunn_ssh_resize");
    out->tunn_ssh_sftp_cancel = (tunn_ssh_sftp_cancel_fn)dlsym(handle, "tunn_ssh_sftp_cancel");
    out->tunn_ssh_sftp_close = (tunn_ssh_sftp_close_fn)dlsym(handle, "tunn_ssh_sftp_close");
    out->tunn_ssh_sftp_op = (tunn_ssh_sftp_op_fn)dlsym(handle, "tunn_ssh_sftp_op");
    out->tunn_ssh_sftp_open = (tunn_ssh_sftp_open_fn)dlsym(handle, "tunn_ssh_sftp_open");
    out->tunn_ssh_sftp_transfer = (tunn_ssh_sftp_transfer_fn)dlsym(handle, "tunn_ssh_sftp_transfer");
    out->tunn_ssh_unix_http = (tunn_ssh_unix_http_fn)dlsym(handle, "tunn_ssh_unix_http");
    out->tunn_ssh_write = (tunn_ssh_write_fn)dlsym(handle, "tunn_ssh_write");
    out->tunn_tun_network_config = (tunn_tun_network_config_fn)dlsym(handle, "tunn_tun_network_config");
    out->tunn_tun_notify_network_change = (tunn_tun_notify_network_change_fn)dlsym(handle, "tunn_tun_notify_network_change");
    out->tunn_tun_set_default_interface = (tunn_tun_set_default_interface_fn)dlsym(handle, "tunn_tun_set_default_interface");
    out->tunn_tun_set_exit = (tunn_tun_set_exit_fn)dlsym(handle, "tunn_tun_set_exit");
    out->tunn_tun_set_protect_callback = (tunn_tun_set_protect_callback_fn)dlsym(handle, "tunn_tun_set_protect_callback");
    out->tunn_tun_set_rewrite_hosts = (tunn_tun_set_rewrite_hosts_fn)dlsym(handle, "tunn_tun_set_rewrite_hosts");
    out->tunn_tun_set_route_policy = (tunn_tun_set_route_policy_fn)dlsym(handle, "tunn_tun_set_route_policy");
    out->tunn_tun_set_status_callback = (tunn_tun_set_status_callback_fn)dlsym(handle, "tunn_tun_set_status_callback");
    out->tunn_tun_set_upstream_dns = (tunn_tun_set_upstream_dns_fn)dlsym(handle, "tunn_tun_set_upstream_dns");
    out->tunn_tun_start_json = (tunn_tun_start_json_fn)dlsym(handle, "tunn_tun_start_json");
    out->tunn_tun_status = (tunn_tun_status_fn)dlsym(handle, "tunn_tun_status");
    out->tunn_tun_stop = (tunn_tun_stop_fn)dlsym(handle, "tunn_tun_stop");
    out->tunn_tun_update_nodes = (tunn_tun_update_nodes_fn)dlsym(handle, "tunn_tun_update_nodes");
    return
        out->tunn_debug_log_clear != NULL &&
        out->tunn_debug_log_configure != NULL &&
        out->tunn_dial_free != NULL &&
        out->tunn_ed25519_generate != NULL &&
        out->tunn_netcheck != NULL &&
        out->tunn_netiface_set != NULL &&
        out->tunn_netiface_set_nat64_prefix != NULL &&
        out->tunn_open_room_agents_blob != NULL &&
        out->tunn_pair_start != NULL &&
        out->tunn_pair_stop != NULL &&
        out->tunn_ping != NULL &&
        out->tunn_relay_exec != NULL &&
        out->tunn_relay_reset != NULL &&
        out->tunn_room_info != NULL &&
        out->tunn_room_watch_start != NULL &&
        out->tunn_room_watch_stop != NULL &&
        out->tunn_set_hardware_ecdh_callback != NULL &&
        out->tunn_set_hardware_signer_callback != NULL &&
        out->tunn_socks_reset != NULL &&
        out->tunn_socks_resume != NULL &&
        out->tunn_socks_set_exit != NULL &&
        out->tunn_socks_set_exit_route != NULL &&
        out->tunn_socks_set_rewrite_hosts != NULL &&
        out->tunn_socks_start != NULL &&
        out->tunn_socks_stop != NULL &&
        out->tunn_socks_update_nodes != NULL &&
        out->tunn_ssh_close != NULL &&
        out->tunn_ssh_connect != NULL &&
        out->tunn_ssh_ctrl_close != NULL &&
        out->tunn_ssh_ctrl_open != NULL &&
        out->tunn_ssh_ctrl_write != NULL &&
        out->tunn_ssh_exec != NULL &&
        out->tunn_ssh_probe != NULL &&
        out->tunn_ssh_pty_request != NULL &&
        out->tunn_ssh_resize != NULL &&
        out->tunn_ssh_sftp_cancel != NULL &&
        out->tunn_ssh_sftp_close != NULL &&
        out->tunn_ssh_sftp_op != NULL &&
        out->tunn_ssh_sftp_open != NULL &&
        out->tunn_ssh_sftp_transfer != NULL &&
        out->tunn_ssh_unix_http != NULL &&
        out->tunn_ssh_write != NULL &&
        out->tunn_tun_network_config != NULL &&
        out->tunn_tun_notify_network_change != NULL &&
        out->tunn_tun_set_default_interface != NULL &&
        out->tunn_tun_set_exit != NULL &&
        out->tunn_tun_set_protect_callback != NULL &&
        out->tunn_tun_set_rewrite_hosts != NULL &&
        out->tunn_tun_set_route_policy != NULL &&
        out->tunn_tun_set_status_callback != NULL &&
        out->tunn_tun_set_upstream_dns != NULL &&
        out->tunn_tun_start_json != NULL &&
        out->tunn_tun_status != NULL &&
        out->tunn_tun_stop != NULL &&
        out->tunn_tun_update_nodes != NULL;
}

typedef struct {
    tunn_dial_free_fn tunn_dial_free;
    tunn_netiface_set_fn tunn_netiface_set;
    tunn_netiface_set_nat64_prefix_fn tunn_netiface_set_nat64_prefix;
    tunn_set_hardware_ecdh_callback_fn tunn_set_hardware_ecdh_callback;
    tunn_set_hardware_signer_callback_fn tunn_set_hardware_signer_callback;
    tunn_tun_network_config_fn tunn_tun_network_config;
    tunn_tun_notify_network_change_fn tunn_tun_notify_network_change;
    tunn_tun_set_default_interface_fn tunn_tun_set_default_interface;
    tunn_tun_set_exit_fn tunn_tun_set_exit;
    tunn_tun_set_protect_callback_fn tunn_tun_set_protect_callback;
    tunn_tun_set_rewrite_hosts_fn tunn_tun_set_rewrite_hosts;
    tunn_tun_set_route_policy_fn tunn_tun_set_route_policy;
    tunn_tun_set_status_callback_fn tunn_tun_set_status_callback;
    tunn_tun_set_upstream_dns_fn tunn_tun_set_upstream_dns;
    tunn_tun_start_json_fn tunn_tun_start_json;
    tunn_tun_status_fn tunn_tun_status;
    tunn_tun_stop_fn tunn_tun_stop;
    tunn_tun_update_nodes_fn tunn_tun_update_nodes;
} tunn_tun_ffi_bindings_t;

static inline bool tunn_ffi_resolve_tun(void *handle, tunn_tun_ffi_bindings_t *out) {
    if (handle == NULL || out == NULL) {
        return false;
    }
    out->tunn_dial_free = (tunn_dial_free_fn)dlsym(handle, "tunn_dial_free");
    out->tunn_netiface_set = (tunn_netiface_set_fn)dlsym(handle, "tunn_netiface_set");
    out->tunn_netiface_set_nat64_prefix = (tunn_netiface_set_nat64_prefix_fn)dlsym(handle, "tunn_netiface_set_nat64_prefix");
    out->tunn_set_hardware_ecdh_callback = (tunn_set_hardware_ecdh_callback_fn)dlsym(handle, "tunn_set_hardware_ecdh_callback");
    out->tunn_set_hardware_signer_callback = (tunn_set_hardware_signer_callback_fn)dlsym(handle, "tunn_set_hardware_signer_callback");
    out->tunn_tun_network_config = (tunn_tun_network_config_fn)dlsym(handle, "tunn_tun_network_config");
    out->tunn_tun_notify_network_change = (tunn_tun_notify_network_change_fn)dlsym(handle, "tunn_tun_notify_network_change");
    out->tunn_tun_set_default_interface = (tunn_tun_set_default_interface_fn)dlsym(handle, "tunn_tun_set_default_interface");
    out->tunn_tun_set_exit = (tunn_tun_set_exit_fn)dlsym(handle, "tunn_tun_set_exit");
    out->tunn_tun_set_protect_callback = (tunn_tun_set_protect_callback_fn)dlsym(handle, "tunn_tun_set_protect_callback");
    out->tunn_tun_set_rewrite_hosts = (tunn_tun_set_rewrite_hosts_fn)dlsym(handle, "tunn_tun_set_rewrite_hosts");
    out->tunn_tun_set_route_policy = (tunn_tun_set_route_policy_fn)dlsym(handle, "tunn_tun_set_route_policy");
    out->tunn_tun_set_status_callback = (tunn_tun_set_status_callback_fn)dlsym(handle, "tunn_tun_set_status_callback");
    out->tunn_tun_set_upstream_dns = (tunn_tun_set_upstream_dns_fn)dlsym(handle, "tunn_tun_set_upstream_dns");
    out->tunn_tun_start_json = (tunn_tun_start_json_fn)dlsym(handle, "tunn_tun_start_json");
    out->tunn_tun_status = (tunn_tun_status_fn)dlsym(handle, "tunn_tun_status");
    out->tunn_tun_stop = (tunn_tun_stop_fn)dlsym(handle, "tunn_tun_stop");
    out->tunn_tun_update_nodes = (tunn_tun_update_nodes_fn)dlsym(handle, "tunn_tun_update_nodes");
    return
        out->tunn_dial_free != NULL &&
        out->tunn_netiface_set != NULL &&
        out->tunn_netiface_set_nat64_prefix != NULL &&
        out->tunn_set_hardware_ecdh_callback != NULL &&
        out->tunn_set_hardware_signer_callback != NULL &&
        out->tunn_tun_network_config != NULL &&
        out->tunn_tun_notify_network_change != NULL &&
        out->tunn_tun_set_default_interface != NULL &&
        out->tunn_tun_set_exit != NULL &&
        out->tunn_tun_set_protect_callback != NULL &&
        out->tunn_tun_set_rewrite_hosts != NULL &&
        out->tunn_tun_set_route_policy != NULL &&
        out->tunn_tun_set_status_callback != NULL &&
        out->tunn_tun_set_upstream_dns != NULL &&
        out->tunn_tun_start_json != NULL &&
        out->tunn_tun_status != NULL &&
        out->tunn_tun_stop != NULL &&
        out->tunn_tun_update_nodes != NULL;
}

#endif /* TUNN_FFI_BINDINGS_G_H */
