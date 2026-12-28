plugins {
    id("com.android.application")
    // The Flutter Gradle Plugin must be applied after the Android and Kotlin Gradle plugins.
    id("dev.flutter.flutter-gradle-plugin")
}

// ── Пилотная подпись (ТЗ «закрыть читерство» п.2.3) ──
// Единый фиксированный keystore для debug и release: SHA-256 сертификата APK
// в CI не меняется от сборки к сборке — сервер принимает аттестации только
// от APK с APK_CERT_SHA256:
//   C52CA13B5546EEF933621D0C1A6CD53B4EEDF61531DF89A56AEF32F9AD85CB6F
// Keystore хранится в репо как base64 (pilot.p12.b64) и материализуется
// при конфигурации (пилотный ключ не секретен: персональные осколки
// защищены TEE-аттестацией устройства, а не подписью APK в отрыве).
// Для прод-релиза замените на секретный keystore в CI-секретах.
val pilotB64 = rootProject.file("android/pilot.p12.b64")
val pilotKeystoreFile = rootProject.file("android/pilot.p12")
val pilotKeystorePassword = "kavery-pilot-2026"

// Декодировать pilot.p12.b64 → pilot.p12 до конфигурации подписи
// (файл генерируется, в git не попадает — см. client/android/.gitignore).
if (!pilotKeystoreFile.exists() && pilotB64.exists()) {
    val bytes = java.util.Base64.getMimeDecoder()
        .decode(pilotB64.readText().replace("\\s".toRegex(), ""))
    pilotKeystoreFile.writeBytes(bytes)
}

android {
    namespace = "app.kavery.shards.kavery_shards"
    compileSdk = flutter.compileSdkVersion

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    defaultConfig {
        applicationId = "app.kavery.shards.kavery_shards"
        // You can update the following values to match your application needs.
        // For more information, see: https://flutter.dev/to/review-gradle-config.
        minSdk = flutter.minSdkVersion
        targetSdk = flutter.targetSdkVersion
        // Uses the version code from pubspec.yaml. When using split APKs, 1000 * ABI_VERSION
        // is added automatically by Flutter. (https://developer.android.com/studio/build/configure-APK-splits#configure-APK-versions)
        // You can force using the value of versionCode by specifying the `-P force-version-code-ignoring-abi=true`
        // flag during build.
        versionCode = flutter.versionCode
        versionName = flutter.versionName
    }

    signingConfigs {
        create("pilot") {
            storeFile = pilotKeystoreFile
            storeType = "PKCS12"
            storePassword = pilotKeystorePassword
            keyAlias = "pilot"
            keyPassword = pilotKeystorePassword
        }
    }

    buildTypes {
        debug {
            // Фиксированная подпись и для debug (пилот собирается в CI debug-APK).
            signingConfig = signingConfigs.getByName("pilot")
        }
        release {
            // Фиксированная пилотная подпись: SHA-256 сертификата стабилен.
            signingConfig = signingConfigs.getByName("pilot")
            isMinifyEnabled = false
            isShrinkResources = false
        }
    }
}

kotlin {
    compilerOptions {
        jvmTarget = org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17
    }
}

flutter {
    source = "../.."
}
