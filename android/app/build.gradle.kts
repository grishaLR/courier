import java.util.Properties

plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.plugin.compose")
    id("org.jetbrains.kotlin.plugin.serialization")
    id("com.google.gms.google-services")
}

val localProps = Properties().apply {
    val f = rootProject.file("local.properties")
    if (f.exists()) load(f.inputStream())
}

android {
    namespace = "social.courier.app"
    // Compose 1.13 needs the 37.1 minor SDK.
    compileSdk {
        version = release(37) {
            minorApiLevel = 1
        }
    }

    defaultConfig {
        applicationId = "social.courier.app"
        minSdk = 26
        targetSdk = 36
        // CI passes -PversionCode / -PversionName; local builds use the defaults.
        versionCode = (project.findProperty("versionCode") as String?)?.toInt() ?: 9
        versionName = project.findProperty("versionName") as String? ?: "1.0"
    }

    // Release signing comes from local.properties (local) or environment
    // variables (CI). Without a keystore, release builds are left unsigned so
    // debug builds and lint still work on a fresh clone.
    fun signingValue(key: String): String? = (localProps[key] as String?) ?: System.getenv(key)
    val keystorePath = signingValue("KEYSTORE_PATH")

    signingConfigs {
        if (keystorePath != null) {
            create("release") {
                storeFile = file(keystorePath)
                storePassword = signingValue("KEYSTORE_PASSWORD")
                keyAlias = signingValue("KEY_ALIAS")
                keyPassword = signingValue("KEY_PASSWORD")
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            signingConfig = signingConfigs.findByName("release")
        }
    }

    buildFeatures {
        compose = true
        buildConfig = true
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }
}

// Android Gradle plugin 9 compiles Kotlin itself (no kotlin-android plugin).
kotlin {
    compilerOptions {
        jvmTarget.set(org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17)
    }
}

dependencies {
    // Compose
    val composeBom = platform("androidx.compose:compose-bom:2026.12.00")
    implementation(composeBom)
    implementation("androidx.compose.material3:material3")
    implementation("androidx.compose.material:material-icons-extended")
    implementation("androidx.compose.ui:ui")
    implementation("androidx.compose.ui:ui-tooling-preview")
    implementation("androidx.activity:activity-compose:1.9.3")
    // Pin above the transitive 1.1.0 (via Play Services); ActivityResult APIs need >= 1.3.0
    implementation("androidx.fragment:fragment-ktx:1.9.1")

    // Serialization (used by ActorSearch typeahead)
    implementation("org.jetbrains.kotlinx:kotlinx-serialization-json:1.13.0")

    // Chrome Custom Tabs (OAuth browser flow)
    implementation("androidx.browser:browser:1.10.0")

    // Networking
    implementation("com.squareup.retrofit2:retrofit:3.0.0")
    implementation("com.squareup.retrofit2:converter-gson:3.0.0")
    implementation("com.squareup.okhttp3:okhttp:4.12.0")

    // Firebase
    implementation(platform("com.google.firebase:firebase-bom:35.3.0"))
    implementation("com.google.firebase:firebase-messaging")

    // UnifiedPush: optional push delivery without Google Play services
    implementation("org.unifiedpush.android:connector:3.3.6")

    // Reports from check pushes run even after the push handler returns
    implementation("androidx.work:work-runtime-ktx:2.12.0")

    // Image loading
    implementation("io.coil-kt:coil-compose:2.7.0")
    implementation("io.coil-kt:coil-gif:2.7.0")

    // Coroutines
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-android:1.11.0")
    implementation("org.jetbrains.kotlinx:kotlinx-coroutines-play-services:1.11.0")

    testImplementation("junit:junit:4.13.2")
}
