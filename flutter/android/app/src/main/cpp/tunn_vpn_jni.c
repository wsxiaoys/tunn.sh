#include <android/log.h>
#include <dlfcn.h>
#include <jni.h>
#include <limits.h>
#include <pthread.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "tunn_ffi_bindings.g.h"

#define LOG_TAG "TunnVpnJni"
#define LOGE(...) __android_log_print(ANDROID_LOG_ERROR, LOG_TAG, __VA_ARGS__)
#define LOGW(...) __android_log_print(ANDROID_LOG_WARN, LOG_TAG, __VA_ARGS__)

static JavaVM *g_jvm = NULL;

static pthread_mutex_t g_lib_mu = PTHREAD_MUTEX_INITIALIZER;
static void *g_lib_handle = NULL;
static bool g_lib_resolved = false;
static tunn_tun_ffi_bindings_t g_ffi;

static pthread_mutex_t g_protect_mu = PTHREAD_MUTEX_INITIALIZER;
static jobject g_vpn_service = NULL;
static jmethodID g_protect_mid = NULL;

static pthread_mutex_t g_status_mu = PTHREAD_MUTEX_INITIALIZER;
static jobject g_status_callback = NULL;
static jmethodID g_status_mid = NULL;

static pthread_mutex_t g_hw_mu = PTHREAD_MUTEX_INITIALIZER;
static jobject g_hw_callback = NULL;
static jmethodID g_hw_sign_mid = NULL;
static jmethodID g_hw_ecdh_mid = NULL;

JNIEXPORT jint JNICALL JNI_OnLoad(JavaVM *vm, void *reserved) {
    (void)reserved;
    g_jvm = vm;
    return JNI_VERSION_1_6;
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
        LOGE("dlsym failed while resolving tunn_tun_* / hardware callback / tunn_dial_free symbols from libtunn.so");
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

/**
 * Invoked synchronously by Go from arbitrary OS threads whenever libtunn dials
 * an outbound socket that must bypass the Android VpnService TUN interface.
 */
static int tunn_protect_fd_trampoline(int fd) {
    if (fd < 0) {
        return -1;
    }

    pthread_mutex_lock(&g_protect_mu);
    JavaVM *jvm = g_jvm;
    jobject global_service = g_vpn_service;
    jmethodID protect_mid = g_protect_mid;
    if (jvm == NULL || global_service == NULL || protect_mid == NULL) {
        pthread_mutex_unlock(&g_protect_mu);
        return -1;
    }

    JNIEnv *env = NULL;
    bool attached = false;
    jint env_rc = (*jvm)->GetEnv(jvm, (void **)&env, JNI_VERSION_1_6);
    if (env_rc == JNI_EDETACHED) {
        if ((*jvm)->AttachCurrentThread(jvm, &env, NULL) != JNI_OK || env == NULL) {
            pthread_mutex_unlock(&g_protect_mu);
            return -1;
        }
        attached = true;
    } else if (env_rc != JNI_OK || env == NULL) {
        pthread_mutex_unlock(&g_protect_mu);
        return -1;
    }

    /* Acquire a local ref under lock so nativeClearProtect cannot release the
     * global ref while CallBooleanMethod is in flight. Unlock before invoking
     * Java to avoid any lock-order inversion. */
    jobject local_service = (*env)->NewLocalRef(env, global_service);
    pthread_mutex_unlock(&g_protect_mu);

    if (local_service == NULL) {
        if (attached) {
            (*jvm)->DetachCurrentThread(jvm);
        }
        return -1;
    }

    jboolean ok = (*env)->CallBooleanMethod(env, local_service, protect_mid, (jint)fd);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        ok = JNI_FALSE;
    }
    (*env)->DeleteLocalRef(env, local_service);

    if (attached) {
        (*jvm)->DetachCurrentThread(jvm);
    }

    return (ok == JNI_TRUE) ? 0 : -1;
}

/**
 * Invoked synchronously by Go from arbitrary OS threads whenever a live TUN
 * session's exit node or transport status changes.
 */
static void tunn_status_trampoline(const char *id, const char *node, const char *status) {
    pthread_mutex_lock(&g_status_mu);
    JavaVM *jvm = g_jvm;
    jobject global_cb = g_status_callback;
    jmethodID status_mid = g_status_mid;
    if (jvm == NULL || global_cb == NULL || status_mid == NULL) {
        pthread_mutex_unlock(&g_status_mu);
        return;
    }

    JNIEnv *env = NULL;
    bool attached = false;
    jint env_rc = (*jvm)->GetEnv(jvm, (void **)&env, JNI_VERSION_1_6);
    if (env_rc == JNI_EDETACHED) {
        if ((*jvm)->AttachCurrentThread(jvm, &env, NULL) != JNI_OK || env == NULL) {
            pthread_mutex_unlock(&g_status_mu);
            return;
        }
        attached = true;
    } else if (env_rc != JNI_OK || env == NULL) {
        pthread_mutex_unlock(&g_status_mu);
        return;
    }

    /* Acquire a local ref under lock so nativeClearStatusCallback cannot release
     * the global ref while CallVoidMethod is in flight. Unlock before invoking
     * Java to avoid any lock-order inversion. */
    jobject local_cb = (*env)->NewLocalRef(env, global_cb);
    pthread_mutex_unlock(&g_status_mu);

    if (local_cb == NULL) {
        if (attached) {
            (*jvm)->DetachCurrentThread(jvm);
        }
        return;
    }

    jstring j_id = NULL;
    jstring j_node = NULL;
    jstring j_status = NULL;

    j_id = (*env)->NewStringUTF(env, id != NULL ? id : "");
    if (j_id != NULL && !(*env)->ExceptionCheck(env)) {
        j_node = (*env)->NewStringUTF(env, node != NULL ? node : "");
    }
    if (j_node != NULL && !(*env)->ExceptionCheck(env)) {
        j_status = (*env)->NewStringUTF(env, status != NULL ? status : "");
    }
    if (j_status != NULL && !(*env)->ExceptionCheck(env)) {
        (*env)->CallVoidMethod(env, local_cb, status_mid, j_id, j_node, j_status);
    }
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
    }
    if (j_id != NULL) {
        (*env)->DeleteLocalRef(env, j_id);
    }
    if (j_node != NULL) {
        (*env)->DeleteLocalRef(env, j_node);
    }
    if (j_status != NULL) {
        (*env)->DeleteLocalRef(env, j_status);
    }
    (*env)->DeleteLocalRef(env, local_cb);

    if (attached) {
        (*jvm)->DetachCurrentThread(jvm);
    }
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
    if (key_id == NULL || key_id[0] == '\0' || out_buf == NULL || out_len == NULL || out_cap == 0) {
        return -1;
    }
    if (input_len > 0 && input == NULL) {
        return -1;
    }
    if (input_len > (size_t)INT32_MAX) {
        return -1;
    }
    if (exact_out_len > 0 && out_cap < exact_out_len) {
        return -1;
    }

    pthread_mutex_lock(&g_hw_mu);
    JavaVM *jvm = g_jvm;
    jobject global_cb = g_hw_callback;
    jmethodID mid = is_ecdh ? g_hw_ecdh_mid : g_hw_sign_mid;
    if (jvm == NULL || global_cb == NULL || mid == NULL) {
        pthread_mutex_unlock(&g_hw_mu);
        return -1;
    }

    JNIEnv *env = NULL;
    bool attached = false;
    jint env_rc = (*jvm)->GetEnv(jvm, (void **)&env, JNI_VERSION_1_6);
    if (env_rc == JNI_EDETACHED) {
        if ((*jvm)->AttachCurrentThread(jvm, &env, NULL) != JNI_OK || env == NULL) {
            pthread_mutex_unlock(&g_hw_mu);
            return -1;
        }
        attached = true;
    } else if (env_rc != JNI_OK || env == NULL) {
        pthread_mutex_unlock(&g_hw_mu);
        return -1;
    }

    /* Acquire a local ref under lock so nativeClearHardwareCallbacks cannot
     * release the global ref while CallObjectMethod is in flight. Unlock before
     * invoking Java to avoid any lock-order inversion. */
    jobject local_cb = (*env)->NewLocalRef(env, global_cb);
    pthread_mutex_unlock(&g_hw_mu);

    if (local_cb == NULL) {
        if (attached) {
            (*jvm)->DetachCurrentThread(jvm);
        }
        return -1;
    }

    int rc = -1;
    jstring j_key_id = NULL;
    jbyteArray j_input = NULL;
    jbyteArray j_out = NULL;

    j_key_id = (*env)->NewStringUTF(env, key_id);
    if (j_key_id != NULL && !(*env)->ExceptionCheck(env)) {
        j_input = (*env)->NewByteArray(env, (jsize)input_len);
    }
    if (j_input != NULL && !(*env)->ExceptionCheck(env) && input_len > 0) {
        (*env)->SetByteArrayRegion(env, j_input, 0, (jsize)input_len, (const jbyte *)input);
    }
    if (j_input != NULL && !(*env)->ExceptionCheck(env)) {
        j_out = (jbyteArray)(*env)->CallObjectMethod(env, local_cb, mid, j_key_id, j_input);
    }
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        j_out = NULL;
    }

    if (j_out != NULL) {
        jsize n = (*env)->GetArrayLength(env, j_out);
        bool len_ok = (exact_out_len > 0)
            ? (n > 0 && (size_t)n == exact_out_len)
            : (n > 0 && (size_t)n <= out_cap);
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
        if (zero_output_array && n > 0) {
            uint8_t zeros[64];
            memset(zeros, 0, sizeof(zeros));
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
        (*env)->DeleteLocalRef(env, j_out);
    }

    if (j_input != NULL) {
        (*env)->DeleteLocalRef(env, j_input);
    }
    if (j_key_id != NULL) {
        (*env)->DeleteLocalRef(env, j_key_id);
    }
    (*env)->DeleteLocalRef(env, local_cb);

    if (attached) {
        (*jvm)->DetachCurrentThread(jvm);
    }
    return rc;
}

static int tunn_hardware_sign_trampoline(
    const char *key_id,
    const uint8_t *payload,
    size_t payload_len,
    uint8_t *out_sig,
    size_t out_sig_cap,
    size_t *out_sig_len) {
    return invoke_hardware_bytes_callback(
        false,
        key_id,
        payload,
        payload_len,
        out_sig,
        out_sig_cap,
        out_sig_len,
        0,
        false);
}

static int tunn_hardware_ecdh_trampoline(
    const char *key_id,
    const uint8_t *peer_pub,
    size_t peer_pub_len,
    uint8_t *out_secret,
    size_t out_secret_cap,
    size_t *out_secret_len) {
    if (peer_pub == NULL || peer_pub_len != 65) {
        if (out_secret_len != NULL) {
            *out_secret_len = 0;
        }
        return -1;
    }
    return invoke_hardware_bytes_callback(
        true,
        key_id,
        peer_pub,
        peer_pub_len,
        out_secret,
        out_secret_cap,
        out_secret_len,
        32,
        true);
}

static jstring take_go_json(JNIEnv *env, char *raw) {
    if (raw == NULL) {
        return (*env)->NewStringUTF(env, "{\"error\":\"native returned null\"}");
    }
    jstring result = (*env)->NewStringUTF(env, raw);
    g_ffi.tunn_dial_free(raw);
    return result;
}

static const char *borrow_utf(JNIEnv *env, jstring s) {
    if (s == NULL) {
        return NULL;
    }
    return (*env)->GetStringUTFChars(env, s, NULL);
}

static void release_utf(JNIEnv *env, jstring s, const char *chars) {
    if (s != NULL && chars != NULL) {
        (*env)->ReleaseStringUTFChars(env, s, chars);
    }
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterProtect(JNIEnv *env, jobject thiz, jobject vpn_service) {
    (void)thiz;
    if (vpn_service == NULL) {
        return JNI_FALSE;
    }
    if (!ensure_libtunn()) {
        return JNI_FALSE;
    }

    if (g_jvm == NULL) {
        (*env)->GetJavaVM(env, &g_jvm);
    }

    jclass cls = (*env)->GetObjectClass(env, vpn_service);
    if (cls == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        return JNI_FALSE;
    }

    jmethodID mid = (*env)->GetMethodID(env, cls, "protect", "(I)Z");
    (*env)->DeleteLocalRef(env, cls);
    if (mid == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        LOGE("VpnService.protect(int) method not found");
        return JNI_FALSE;
    }

    jobject new_global = (*env)->NewGlobalRef(env, vpn_service);
    if (new_global == NULL) {
        return JNI_FALSE;
    }

    pthread_mutex_lock(&g_protect_mu);
    jobject old_global = g_vpn_service;
    g_vpn_service = new_global;
    g_protect_mid = mid;
    pthread_mutex_unlock(&g_protect_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }

    g_ffi.tunn_tun_set_protect_callback(tunn_protect_fd_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearProtect(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_tun_set_protect_callback_fn fn_set_protect = NULL;
    pthread_mutex_lock(&g_lib_mu);
    if (g_lib_resolved) {
        fn_set_protect = g_ffi.tunn_tun_set_protect_callback;
    }
    pthread_mutex_unlock(&g_lib_mu);

    if (fn_set_protect != NULL) {
        fn_set_protect(NULL);
    }

    pthread_mutex_lock(&g_protect_mu);
    jobject old_global = g_vpn_service;
    g_vpn_service = NULL;
    g_protect_mid = NULL;
    pthread_mutex_unlock(&g_protect_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterStatusCallback(JNIEnv *env, jobject thiz, jobject callback) {
    (void)thiz;
    if (callback == NULL) {
        return JNI_FALSE;
    }
    if (!ensure_libtunn()) {
        return JNI_FALSE;
    }

    if (g_jvm == NULL) {
        (*env)->GetJavaVM(env, &g_jvm);
    }

    jclass cls = (*env)->GetObjectClass(env, callback);
    if (cls == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        return JNI_FALSE;
    }

    jmethodID mid = (*env)->GetMethodID(
        env,
        cls,
        "onStatusChanged",
        "(Ljava/lang/String;Ljava/lang/String;Ljava/lang/String;)V");
    (*env)->DeleteLocalRef(env, cls);
    if (mid == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        LOGE("TunnVpnStatusCallback.onStatusChanged(String, String, String) method not found");
        return JNI_FALSE;
    }

    jobject new_global = (*env)->NewGlobalRef(env, callback);
    if (new_global == NULL) {
        return JNI_FALSE;
    }

    pthread_mutex_lock(&g_status_mu);
    jobject old_global = g_status_callback;
    g_status_callback = new_global;
    g_status_mid = mid;
    pthread_mutex_unlock(&g_status_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }

    g_ffi.tunn_tun_set_status_callback(tunn_status_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearStatusCallback(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_tun_set_status_callback_fn fn_set_status = NULL;
    pthread_mutex_lock(&g_lib_mu);
    if (g_lib_resolved) {
        fn_set_status = g_ffi.tunn_tun_set_status_callback;
    }
    pthread_mutex_unlock(&g_lib_mu);

    if (fn_set_status != NULL) {
        fn_set_status(NULL);
    }

    pthread_mutex_lock(&g_status_mu);
    jobject old_global = g_status_callback;
    g_status_callback = NULL;
    g_status_mid = NULL;
    pthread_mutex_unlock(&g_status_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }
}

JNIEXPORT jboolean JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeRegisterHardwareCallbacks(JNIEnv *env, jobject thiz, jobject callback) {
    (void)thiz;
    if (callback == NULL) {
        return JNI_FALSE;
    }
    if (!ensure_libtunn()) {
        return JNI_FALSE;
    }

    if (g_jvm == NULL) {
        (*env)->GetJavaVM(env, &g_jvm);
    }

    jclass cls = (*env)->GetObjectClass(env, callback);
    if (cls == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        return JNI_FALSE;
    }

    jmethodID sign_mid = (*env)->GetMethodID(env, cls, "sign", "(Ljava/lang/String;[B)[B");
    if (sign_mid == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        (*env)->DeleteLocalRef(env, cls);
        LOGE("TunnHardwareKeyCallback.sign(String, byte[]) method not found");
        return JNI_FALSE;
    }

    jmethodID ecdh_mid = (*env)->GetMethodID(env, cls, "ecdh", "(Ljava/lang/String;[B)[B");
    (*env)->DeleteLocalRef(env, cls);
    if (ecdh_mid == NULL) {
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
        LOGE("TunnHardwareKeyCallback.ecdh(String, byte[]) method not found");
        return JNI_FALSE;
    }

    jobject new_global = (*env)->NewGlobalRef(env, callback);
    if (new_global == NULL) {
        return JNI_FALSE;
    }

    pthread_mutex_lock(&g_hw_mu);
    jobject old_global = g_hw_callback;
    g_hw_callback = new_global;
    g_hw_sign_mid = sign_mid;
    g_hw_ecdh_mid = ecdh_mid;
    pthread_mutex_unlock(&g_hw_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }

    g_ffi.tunn_set_hardware_signer_callback(tunn_hardware_sign_trampoline);
    g_ffi.tunn_set_hardware_ecdh_callback(tunn_hardware_ecdh_trampoline);
    return JNI_TRUE;
}

JNIEXPORT void JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeClearHardwareCallbacks(JNIEnv *env, jobject thiz) {
    (void)thiz;
    tunn_set_hardware_signer_callback_fn fn_set_signer = NULL;
    tunn_set_hardware_ecdh_callback_fn fn_set_ecdh = NULL;
    pthread_mutex_lock(&g_lib_mu);
    if (g_lib_resolved) {
        fn_set_signer = g_ffi.tunn_set_hardware_signer_callback;
        fn_set_ecdh = g_ffi.tunn_set_hardware_ecdh_callback;
    }
    pthread_mutex_unlock(&g_lib_mu);

    if (fn_set_signer != NULL) {
        fn_set_signer(NULL);
    }
    if (fn_set_ecdh != NULL) {
        fn_set_ecdh(NULL);
    }

    pthread_mutex_lock(&g_hw_mu);
    jobject old_global = g_hw_callback;
    g_hw_callback = NULL;
    g_hw_sign_mid = NULL;
    g_hw_ecdh_mid = NULL;
    pthread_mutex_unlock(&g_hw_mu);

    if (old_global != NULL) {
        (*env)->DeleteGlobalRef(env, old_global);
    }
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStart(
    JNIEnv *env,
    jobject thiz,
    jint fd,
    jint mtu,
    jstring j_relay,
    jstring j_key_pem,
    jstring j_host_key_line,
    jstring j_nodes_json,
    jstring j_exit_node,
    jstring j_route_policy,
    jstring j_upstream_dns) {
    (void)thiz;
    if (!ensure_libtunn()) {
        if (fd > 0) {
            close((int)fd);
        }
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }

    const char *relay = borrow_utf(env, j_relay);
    const char *key_pem = borrow_utf(env, j_key_pem);
    const char *host_key_line = borrow_utf(env, j_host_key_line);
    const char *nodes_json = borrow_utf(env, j_nodes_json);
    const char *exit_node = borrow_utf(env, j_exit_node);
    const char *route_policy = borrow_utf(env, j_route_policy);
    const char *upstream_dns = borrow_utf(env, j_upstream_dns);

    char *raw = g_ffi.tunn_tun_start(
        (int)fd,
        (int)mtu,
        relay,
        key_pem,
        host_key_line,
        nodes_json,
        exit_node,
        route_policy,
        upstream_dns);

    release_utf(env, j_relay, relay);
    release_utf(env, j_key_pem, key_pem);
    release_utf(env, j_host_key_line, host_key_line);
    release_utf(env, j_nodes_json, nodes_json);
    release_utf(env, j_exit_node, exit_node);
    release_utf(env, j_route_policy, route_policy);
    release_utf(env, j_upstream_dns, upstream_dns);

    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStop(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    char *raw = g_ffi.tunn_tun_stop(id);
    release_utf(env, j_id, id);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeUpdateNodes(
    JNIEnv *env,
    jobject thiz,
    jstring j_id,
    jstring j_nodes_json) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    const char *nodes_json = borrow_utf(env, j_nodes_json);
    char *raw = g_ffi.tunn_tun_update_nodes(id, nodes_json);
    release_utf(env, j_id, id);
    release_utf(env, j_nodes_json, nodes_json);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetExit(
    JNIEnv *env,
    jobject thiz,
    jstring j_id,
    jstring j_node_name) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    const char *node_name = borrow_utf(env, j_node_name);
    char *raw = g_ffi.tunn_tun_set_exit(id, node_name);
    release_utf(env, j_id, id);
    release_utf(env, j_node_name, node_name);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetRoutePolicy(
    JNIEnv *env,
    jobject thiz,
    jstring j_id,
    jstring j_policy) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    const char *policy = borrow_utf(env, j_policy);
    char *raw = g_ffi.tunn_tun_set_route_policy(id, policy);
    release_utf(env, j_id, id);
    release_utf(env, j_policy, policy);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeSetRewriteHosts(
    JNIEnv *env,
    jobject thiz,
    jstring j_id,
    jstring j_origins_json) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    const char *origins_json = borrow_utf(env, j_origins_json);
    char *raw = g_ffi.tunn_tun_set_rewrite_hosts(id, origins_json);
    release_utf(env, j_id, id);
    release_utf(env, j_origins_json, origins_json);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeNotifyNetworkChange(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    char *raw = g_ffi.tunn_tun_notify_network_change(id);
    release_utf(env, j_id, id);
    return take_go_json(env, raw);
}

JNIEXPORT jstring JNICALL
Java_sh_tunn_app_TunnVpnNative_nativeStatus(JNIEnv *env, jobject thiz, jstring j_id) {
    (void)thiz;
    if (!ensure_libtunn()) {
        return (*env)->NewStringUTF(env, "{\"error\":\"libtunn.so unavailable\"}");
    }
    const char *id = borrow_utf(env, j_id);
    char *raw = g_ffi.tunn_tun_status(id);
    release_utf(env, j_id, id);
    return take_go_json(env, raw);
}
