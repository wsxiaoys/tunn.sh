#include <android/log.h>
#include <dlfcn.h>
#include <jni.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdint.h>
#include <string.h>
#include <unistd.h>

#include "tunn_ffi_bindings.g.h"

#define LOG_TAG "TunnVpnJni"
#define LOGE(...) __android_log_print(ANDROID_LOG_ERROR, LOG_TAG, __VA_ARGS__)

typedef struct {
    pthread_mutex_t mu;
    jobject obj;
    jmethodID mid0;
    jmethodID mid1;
} jni_cb_slot_t;

typedef struct {
    JavaVM *jvm;
    JNIEnv *env;
    jobject local_obj;
    jmethodID mid;
    bool attached;
} jni_cb_call_t;

typedef char *(*tunn_json_1s_fn)(const char *a);
typedef char *(*tunn_json_2s_fn)(const char *a, const char *b);

static _Atomic(JavaVM *) g_jvm;

static pthread_mutex_t g_lib_mu = PTHREAD_MUTEX_INITIALIZER;
static void *g_lib_handle = NULL;
static bool g_lib_resolved = false;
static tunn_tun_ffi_bindings_t g_ffi;

static jni_cb_slot_t g_protect_slot = {PTHREAD_MUTEX_INITIALIZER, NULL, NULL, NULL};
static jni_cb_slot_t g_status_slot = {PTHREAD_MUTEX_INITIALIZER, NULL, NULL, NULL};
static jni_cb_slot_t g_hw_slot = {PTHREAD_MUTEX_INITIALIZER, NULL, NULL, NULL};

JNIEXPORT jint JNICALL JNI_OnLoad(JavaVM *vm, void *reserved) {
    (void)reserved;
    atomic_store_explicit(&g_jvm, vm, memory_order_release);
    return JNI_VERSION_1_6;
}

static void clear_pending_exception(JNIEnv *env) {
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
    }
}

static bool ensure_jvm(JNIEnv *env) {
    if (atomic_load_explicit(&g_jvm, memory_order_acquire) != NULL) {
        return true;
    }
    JavaVM *vm = NULL;
    if ((*env)->GetJavaVM(env, &vm) != JNI_OK || vm == NULL) {
        LOGE("GetJavaVM failed");
        return false;
    }
    atomic_store_explicit(&g_jvm, vm, memory_order_release);
    return true;
}

static bool resolve_libtunn_locked(void) {
    if (g_lib_resolved) {
        return true;
    }
    if (g_lib_handle == NULL) {
        g_lib_handle = dlopen("libtunn.so", RTLD_NOW | RTLD_GLOBAL);
        if (g_lib_handle == NULL) {
            LOGE("dlopen(libtunn.so) failed: %s", dlerror());
            return false;
        }
    }
    if (!tunn_ffi_resolve_tun(g_lib_handle, &g_ffi)) {
        LOGE("dlsym failed while resolving tunn_tun_* / netiface / hardware callback / tunn_dial_free symbols from libtunn.so");
        return false;
    }
    g_lib_resolved = true;
    return true;
}

static bool ensure_libtunn(void) {
    pthread_mutex_lock(&g_lib_mu);
    bool ok = resolve_libtunn_locked();
    pthread_mutex_unlock(&g_lib_mu);
    return ok;
}

static bool get_resolved_ffi(tunn_tun_ffi_bindings_t *out) {
    pthread_mutex_lock(&g_lib_mu);
    bool resolved = g_lib_resolved;
    if (resolved) {
        *out = g_ffi;
    }
    pthread_mutex_unlock(&g_lib_mu);
    return resolved;
}

static bool jni_cb_acquire(jni_cb_slot_t *slot, bool use_mid1, jni_cb_call_t *out) {
    JavaVM *jvm = atomic_load_explicit(&g_jvm, memory_order_acquire);
    if (jvm == NULL) {
        return false;
    }

    JNIEnv *env = NULL;
    bool attached = false;
    jint env_rc = (*jvm)->GetEnv(jvm, (void **)&env, JNI_VERSION_1_6);
    if (env_rc == JNI_EDETACHED) {
        pthread_mutex_lock(&slot->mu);
        bool ready = slot->obj != NULL && (use_mid1 ? slot->mid1 : slot->mid0) != NULL;
        pthread_mutex_unlock(&slot->mu);
        if (!ready) {
            return false;
        }
        /* Unlock before AttachCurrentThread so native mutexes are never held
         * across ART thread attachment or GC safepoints. */
        if ((*jvm)->AttachCurrentThread(jvm, &env, NULL) != JNI_OK || env == NULL) {
            return false;
        }
        attached = true;
    } else if (env_rc != JNI_OK || env == NULL) {
        return false;
    }

    /* Preserve any pending exception on an already-attached caller thread. */
    if (!attached && (*env)->ExceptionCheck(env)) {
        return false;
    }

    if ((*env)->PushLocalFrame(env, 8) != JNI_OK) {
        clear_pending_exception(env);
        if (attached) {
            (*jvm)->DetachCurrentThread(jvm);
        }
        return false;
    }

    /* Acquire a local ref under lock so nativeClear* cannot delete the global
     * ref while the Java call is in flight, then unlock before invoking Java. */
    pthread_mutex_lock(&slot->mu);
    jmethodID mid = use_mid1 ? slot->mid1 : slot->mid0;
    jobject local_obj = (slot->obj != NULL && mid != NULL)
        ? (*env)->NewLocalRef(env, slot->obj)
        : NULL;
    pthread_mutex_unlock(&slot->mu);

    if (local_obj == NULL) {
        clear_pending_exception(env);
        (*env)->PopLocalFrame(env, NULL);
        if (attached) {
            (*jvm)->DetachCurrentThread(jvm);
        }
        return false;
    }

    out->jvm = jvm;
    out->env = env;
    out->local_obj = local_obj;
    out->mid = mid;
    out->attached = attached;
    return true;
}

static void jni_cb_release(jni_cb_call_t *call) {
    (*call->env)->PopLocalFrame(call->env, NULL);
    if (call->attached) {
        (*call->jvm)->DetachCurrentThread(call->jvm);
    }
}

static jmethodID resolve_method(JNIEnv *env, jclass cls, const char *name, const char *sig) {
    jmethodID mid = (*env)->GetMethodID(env, cls, name, sig);
    if (mid == NULL) {
        clear_pending_exception(env);
        LOGE("JNI callback method %s%s not found", name, sig);
    }
    return mid;
}

static bool jni_cb_register(
    JNIEnv *env,
    jni_cb_slot_t *slot,
    jobject target,
    const char *m0_name,
    const char *m0_sig,
    const char *m1_name,
    const char *m1_sig) {
    if (target == NULL || !ensure_libtunn() || !ensure_jvm(env)) {
        return false;
    }

    jclass cls = (*env)->GetObjectClass(env, target);
    if (cls == NULL) {
        clear_pending_exception(env);
        return false;
    }

    jmethodID mid0 = resolve_method(env, cls, m0_name, m0_sig);
    jmethodID mid1 = (mid0 != NULL && m1_name != NULL && m1_sig != NULL)
        ? resolve_method(env, cls, m1_name, m1_sig)
        : NULL;
    (*env)->DeleteLocalRef(env, cls);
    if (mid0 == NULL || (m1_name != NULL && m1_sig != NULL && mid1 == NULL)) {
        return false;
    }

    jobject new_global = (*env)->NewGlobalRef(env, target);
    if (new_global == NULL) {
        clear_pending_exception(env);
        return false;
    }

    pthread_mutex_lock(&slot->mu);
    jobject old_global = slot->obj;
    slot->obj = new_global;
    slot->mid0 = mid0;
    slot->mid1 = mid1;
    pthread_mutex_unlock(&slot->mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }
    return true;
}

static void jni_cb_clear_slot(JNIEnv *env, jni_cb_slot_t *slot) {
    pthread_mutex_lock(&slot->mu);
    jobject old_global = slot->obj;
    slot->obj = NULL;
    slot->mid0 = NULL;
    slot->mid1 = NULL;
    pthread_mutex_unlock(&slot->mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }
}

/**
 * Invoked synchronously by Go from arbitrary OS threads whenever libtunn dials
 * an outbound socket that must bypass the Android VpnService TUN interface.
 */
static int tunn_protect_fd_trampoline(int fd) {
    if (fd < 0) {
        return -1;
    }

    jni_cb_call_t call;
    if (!jni_cb_acquire(&g_protect_slot, false, &call)) {
        return -1;
    }

    jboolean ok = (*call.env)->CallBooleanMethod(call.env, call.local_obj, call.mid, (jint)fd);
    if ((*call.env)->ExceptionCheck(call.env)) {
        (*call.env)->ExceptionClear(call.env);
        ok = JNI_FALSE;
    }

    jni_cb_release(&call);
    return (ok == JNI_TRUE) ? 0 : -1;
}

/**
 * Invoked synchronously by Go from arbitrary OS threads whenever a live TUN
 * session's exit node or transport status changes.
 */
static void tunn_status_trampoline(const char *id, const char *node, const char *status) {
    jni_cb_call_t call;
    if (!jni_cb_acquire(&g_status_slot, false, &call)) {
        return;
    }

    JNIEnv *env = call.env;
    jstring j_id = (*env)->NewStringUTF(env, id != NULL ? id : "");
    jstring j_node = NULL;
    jstring j_status = NULL;

    if (j_id != NULL && !(*env)->ExceptionCheck(env)) {
        j_node = (*env)->NewStringUTF(env, node != NULL ? node : "");
    }
    if (j_node != NULL && !(*env)->ExceptionCheck(env)) {
        j_status = (*env)->NewStringUTF(env, status != NULL ? status : "");
    }
    if (j_status != NULL && !(*env)->ExceptionCheck(env)) {
        (*env)->CallVoidMethod(env, call.local_obj, call.mid, j_id, j_node, j_status);
    }
    clear_pending_exception(env);

    jni_cb_release(&call);
}

/**
 * Shared synchronous trampoline invoked by Go from arbitrary OS threads for
 * hardware P-256 ECDSA signing (`is_ecdh == false`) and P-256 ECDH key
 * agreement (`is_ecdh == true`).
 */
static int invoke_hardware_bytes_callback(
    bool is_ecdh,
    const char *key_id,
    const uint8_t *input,
    size_t input_len,
    uint8_t *out_buf,
    size_t out_cap,
    size_t *out_len,
    size_t exact_out_len,
    bool zero_output_array) {
    if (out_len != NULL) {
        *out_len = 0;
    }
    if (key_id == NULL || key_id[0] == '\0' || out_buf == NULL || out_len == NULL
        || out_cap == 0 || (input_len > 0 && input == NULL)
        || input_len > (size_t)INT32_MAX || (exact_out_len > 0 && out_cap < exact_out_len)) {
        return -1;
    }

    jni_cb_call_t call;
    if (!jni_cb_acquire(&g_hw_slot, is_ecdh, &call)) {
        return -1;
    }

    JNIEnv *env = call.env;
    int rc = -1;
    jstring j_key_id = (*env)->NewStringUTF(env, key_id);
    jbyteArray j_input = NULL;
    jbyteArray j_out = NULL;

    if (j_key_id != NULL && !(*env)->ExceptionCheck(env)) {
        j_input = (*env)->NewByteArray(env, (jsize)input_len);
    }
    if (j_input != NULL && !(*env)->ExceptionCheck(env) && input_len > 0) {
        (*env)->SetByteArrayRegion(env, j_input, 0, (jsize)input_len, (const jbyte *)input);
    }
    if (j_input != NULL && !(*env)->ExceptionCheck(env)) {
        j_out = (jbyteArray)(*env)->CallObjectMethod(env, call.local_obj, call.mid, j_key_id, j_input);
    }
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        j_out = NULL;
    }

    if (j_out != NULL) {
        jsize n = (*env)->GetArrayLength(env, j_out);
        bool len_ok = n > 0 && (exact_out_len > 0 ? (size_t)n == exact_out_len : (size_t)n <= out_cap);
        if (len_ok && (size_t)n <= out_cap) {
            (*env)->GetByteArrayRegion(env, j_out, 0, n, (jbyte *)out_buf);
            if ((*env)->ExceptionCheck(env)) {
                (*env)->ExceptionClear(env);
                memset(out_buf, 0, (size_t)n);
            } else {
                *out_len = (size_t)n;
                rc = 0;
            }
        }
        /* Zero the Java secret buffer before PopLocalFrame invalidates j_out. */
        if (zero_output_array && n > 0) {
            uint8_t zeros[64] = {0};
            jsize offset = 0;
            while (offset < n) {
                jsize chunk = (n - offset > (jsize)sizeof(zeros)) ? (jsize)sizeof(zeros) : (n - offset);
                (*env)->SetByteArrayRegion(env, j_out, offset, chunk, (const jbyte *)zeros);
                if ((*env)->ExceptionCheck(env)) {
                    (*env)->ExceptionClear(env);
                    break;
                }
                offset += chunk;
            }
        }
    }

    jni_cb_release(&call);
    return rc;
}

static int tunn_hardware_sign_trampoline(
    const char *key_id, const uint8_t *payload, size_t payload_len,
    uint8_t *out_sig, size_t out_sig_cap, size_t *out_sig_len) {
    return invoke_hardware_bytes_callback(
        false, key_id, payload, payload_len, out_sig, out_sig_cap, out_sig_len, 0, false);
}

static int tunn_hardware_ecdh_trampoline(
    const char *key_id, const uint8_t *peer_pub, size_t peer_pub_len,
    uint8_t *out_secret, size_t out_secret_cap, size_t *out_secret_len) {
    if (peer_pub == NULL || peer_pub_len != 65) {
        if (out_secret_len != NULL) {
            *out_secret_len = 0;
        }
        return -1;
    }
    return invoke_hardware_bytes_callback(
        true, key_id, peer_pub, peer_pub_len, out_secret, out_secret_cap, out_secret_len, 32, true);
}

static jstring libtunn_unavailable_json(JNIEnv *env) {
    return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
}

static jstring take_go_json(JNIEnv *env, char *raw) {
    if (raw == NULL) {
        return (*env)->NewStringUTF(env, "{\"error\":\"native returned null\"}");
    }
    jstring result = (*env)->NewStringUTF(env, raw);
    g_ffi.tunn_dial_free(raw);
    return result;
}

static bool borrow_utf(JNIEnv *env, jstring s, const char **out) {
    *out = NULL;
    if (s == NULL) {
        return true;
    }
    const char *chars = (*env)->GetStringUTFChars(env, s, NULL);
    if (chars == NULL) {
        return false;
    }
    *out = chars;
    return true;
}

static void release_utf(JNIEnv *env, jstring s, const char *chars) {
    if (s != NULL && chars != NULL) {
        (*env)->ReleaseStringUTFChars(env, s, chars);
    }
}

static jstring call_go_json_1s(JNIEnv *env, tunn_json_1s_fn fn, jstring j_a) {
    const char *a = NULL;
    if (!borrow_utf(env, j_a, &a)) {
        return NULL;
    }
    char *raw = fn(a);
    release_utf(env, j_a, a);
    return take_go_json(env, raw);
}

static jstring call_go_json_2s(JNIEnv *env, tunn_json_2s_fn fn, jstring j_a, jstring j_b) {
    const char *a = NULL;
    const char *b = NULL;
    if (!borrow_utf(env, j_a, &a) || !borrow_utf(env, j_b, &b)) {
        release_utf(env, j_a, a);
        release_utf(env, j_b, b);
        return NULL;
    }
    char *raw = fn(a, b);
    release_utf(env, j_a, a);
    release_utf(env, j_b, b);
    return take_go_json(env, raw);
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterProtect(JNIEnv *env, jobject thiz, jobject vpn_service) {
    (void)thiz;
    if (!jni_cb_register(env, &g_protect_slot, vpn_service, "protect", "(I)Z", NULL, NULL)) {
        return JNI_FALSE;
    }
    g_ffi.tunn_tun_set_protect_callback(tunn_protect_fd_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearProtect(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_tun_ffi_bindings_t ffi;
    if (get_resolved_ffi(&ffi)) {
        ffi.tunn_tun_set_protect_callback(NULL);
    }
    jni_cb_clear_slot(env, &g_protect_slot);
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterStatusCallback(JNIEnv *env, jobject thiz, jobject callback) {
    (void)thiz;
    if (!jni_cb_register(env, &g_status_slot, callback,
            "onStatusChanged", "(Ljava/lang/String;Ljava/lang/String;Ljava/lang/String;)V", NULL, NULL)) {
        return JNI_FALSE;
    }
    g_ffi.tunn_tun_set_status_callback(tunn_status_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearStatusCallback(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_tun_ffi_bindings_t ffi;
    if (get_resolved_ffi(&ffi)) {
        ffi.tunn_tun_set_status_callback(NULL);
    }
    jni_cb_clear_slot(env, &g_status_slot);
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterHardwareCallbacks(JNIEnv *env, jobject thiz, jobject callback) {
    (void)thiz;
    if (!jni_cb_register(env, &g_hw_slot, callback,
            "sign", "(Ljava/lang/String;[B)[B", "ecdh", "(Ljava/lang/String;[B)[B")) {
        return JNI_FALSE;
    }
    g_ffi.tunn_set_hardware_signer_callback(tunn_hardware_sign_trampoline);
    g_ffi.tunn_set_hardware_ecdh_callback(tunn_hardware_ecdh_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearHardwareCallbacks(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_tun_ffi_bindings_t ffi;
    if (get_resolved_ffi(&ffi)) {
        ffi.tunn_set_hardware_signer_callback(NULL);
        ffi.tunn_set_hardware_ecdh_callback(NULL);
    }
    jni_cb_clear_slot(env, &g_hw_slot);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeNetworkConfig(JNIEnv *env, jobject thiz) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return libtunn_unavailable_json(env);
    }
    return take_go_json(env, g_ffi.tunn_tun_network_config());
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStartJson(
    JNIEnv *env, jobject thiz, jint fd, jstring j_key_pem, jstring j_config_json) {
    (void)thiz;
    if (!ensure_libtunn()) {
        if (fd >= 0) {
            close((int)fd);
        }
        return libtunn_unavailable_json(env);
    }

    const char *key_pem = NULL;
    const char *config_json = NULL;
    bool ok = borrow_utf(env, j_key_pem, &key_pem)
        && borrow_utf(env, j_config_json, &config_json);

    char *raw = NULL;
    if (ok) {
        raw = g_ffi.tunn_tun_start_json((int)fd, key_pem, config_json);
    } else if (fd >= 0) {
        close((int)fd);
    }

    release_utf(env, j_key_pem, key_pem);
    release_utf(env, j_config_json, config_json);
    return ok ? take_go_json(env, raw) : NULL;
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStop(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    return ensure_libtunn() ? call_go_json_1s(env, g_ffi.tunn_tun_stop, j_id) : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeUpdateNodes(JNIEnv *env, jobject thiz, jstring j_id, jstring j_nodes_json) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_2s(env, g_ffi.tunn_tun_update_nodes, j_id, j_nodes_json)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetExit(JNIEnv *env, jobject thiz, jstring j_id, jstring j_node_name) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_2s(env, g_ffi.tunn_tun_set_exit, j_id, j_node_name)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetRoutePolicy(JNIEnv *env, jobject thiz, jstring j_id, jstring j_policy) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_2s(env, g_ffi.tunn_tun_set_route_policy, j_id, j_policy)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetRewriteHosts(JNIEnv *env, jobject thiz, jstring j_id, jstring j_origins_json) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_2s(env, g_ffi.tunn_tun_set_rewrite_hosts, j_id, j_origins_json)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetUpstreamDNS(JNIEnv *env, jobject thiz, jstring j_id, jstring j_upstream_dns) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_2s(env, g_ffi.tunn_tun_set_upstream_dns, j_id, j_upstream_dns)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeNotifyNetworkChange(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_1s(env, g_ffi.tunn_tun_notify_network_change, j_id)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStatus(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_1s(env, g_ffi.tunn_tun_status, j_id)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetPlatformInterfaces(
    JNIEnv *env, jobject thiz, jstring j_interfaces_json) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_1s(env, g_ffi.tunn_netiface_set, j_interfaces_json)
        : libtunn_unavailable_json(env);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetNat64Prefix(
    JNIEnv *env, jobject thiz, jstring j_prefix) {
    (void)thiz;
    return ensure_libtunn()
        ? call_go_json_1s(env, g_ffi.tunn_netiface_set_nat64_prefix, j_prefix)
        : libtunn_unavailable_json(env);
}
