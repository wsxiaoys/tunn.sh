cmake_minimum_required(VERSION 3.22.1)
project(tunn_vpn_jni C)

add_library(tunn_vpn_jni SHARED tunn_vpn_jni.c)

find_library(log-lib log)

target_link_libraries(tunn_vpn_jni ${log-lib} dl)

# Preserve 16KB ELF LOAD segment alignment required by Android 15+ / Google Play.
target_link_options(tunn_vpn_jni PRIVATE "-Wl,-z,max-page-size=16384")
