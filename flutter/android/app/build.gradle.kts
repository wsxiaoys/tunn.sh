import java.io.FileInputStream
import java.util.Properties

plugins {
    id("com.android.application")
    // The Flutter Gradle Plugin must be applied after the Android and Kotlin Gradle plugins.
    id("dev.flutter.flutter-gradle-plugin")
}

// Activate Firebase/FCM automatically once an operator drops in app/google-services.json,
// while keeping placeholder builds green before Firebase Console setup.
if (file("google-services.json").exists()) {
    apply(plugin = "com.google.gms.google-services")
}

// Use release signing once an operator drops in android/key.properties,
// while keeping placeholder builds green with the debug fallback.
val keyPropertiesFile = rootProject.file("key.properties")
val hasReleaseKeystore = keyPropertiesFile.exists()
val keyProperties = Properties().apply {
    if (hasReleaseKeystore) {
        FileInputStream(keyPropertiesFile).use { load(it) }
    }
}

android {
    namespace = "sh.tunn.app"
    compileSdk = flutter.compileSdkVersion
    ndkVersion = flutter.ndkVersion

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    defaultConfig {
        applicationId = "sh.tunn.app"
        minSdk = maxOf(flutter.minSdkVersion, 24)
        targetSdk = flutter.targetSdkVersion
        versionCode = flutter.versionCode
        versionName = flutter.versionName
    }

    externalNativeBuild {
        cmake {
            path = file("src/main/cpp/CMakeLists.txt")
        }
    }

    signingConfigs {
        if (hasReleaseKeystore) {
            create("release") {
                storeFile = file(requireNotNull(keyProperties.getProperty("storeFile")) {
                    "storeFile is not set in key.properties"
                })
                storePassword = requireNotNull(keyProperties.getProperty("storePassword")) {
                    "storePassword is not set in key.properties"
                }
                keyAlias = requireNotNull(keyProperties.getProperty("keyAlias")) {
                    "keyAlias is not set in key.properties"
                }
                keyPassword = requireNotNull(keyProperties.getProperty("keyPassword")) {
                    "keyPassword is not set in key.properties"
                }
            }
        }
    }

    buildTypes {
        release {
            signingConfig = if (hasReleaseKeystore) {
                signingConfigs.getByName("release")
            } else {
                signingConfigs.getByName("debug")
            }
        }
    }

    // Pool transitions log via android.util.Log and teardownWebView instantiates WebViewClient();
    // return default values so plain JVM unit tests do not throw RuntimeException("Stub!").
    testOptions {
        unitTests {
            isReturnDefaultValues = true
        }
    }
}

kotlin {
    compilerOptions {
        jvmTarget = org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.15.0")
    implementation("androidx.swiperefreshlayout:swiperefreshlayout:1.1.0")
    implementation("androidx.webkit:webkit:1.12.1")
    implementation("com.google.firebase:firebase-messaging:24.1.0")
    implementation("org.bouncycastle:bcprov-jdk18on:1.79")

    testImplementation("junit:junit:4.13.2")
    testImplementation("org.json:json:20240303")
    testImplementation("org.mockito:mockito-core:5.14.2")
}

flutter {
    source = "../.."
}
