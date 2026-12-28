package app.kavery.shards.kavery_shards

import android.app.AppOpsManager
import android.content.Context
import android.hardware.Sensor
import android.hardware.SensorEvent
import android.hardware.SensorEventListener
import android.hardware.SensorManager
import android.location.LocationManager
import android.os.Build
import android.os.Process
import android.provider.Settings
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import android.util.Base64
import android.view.Surface
import io.flutter.embedding.android.FlutterActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodChannel
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.PrivateKey
import java.security.Signature
import java.security.spec.ECGenParameterSpec

// MainActivity + каналы для радара и античита:
//   MethodChannel «kavery/display» — поворот дисплея (Surface.ROTATION_* → 0..3);
//   EventChannel «kavery/orientation» — поток TYPE_ROTATION_VECTOR (фьюзд сенсор);
//   MethodChannel «kavery/integrity» — античит (ТЗ «закрыть читерство» п.3/п.10):
//     • checkMockLocation — признаки подмены геолокации (isMock/isFromMockProvider,
//       Settings.Secure.ALLOW_MOCK_LOCATION, AppOpsManager OPSTR_MOCK_LOCATION);
//     • generateKeyAttestation — новый EC P-256 ключ в AndroidKeyStore с
//       setAttestationChallenge(challenge), подпись SHA256(challenge_hex|payload)
//       приватным ключом, возврат цепочки X.509 (лист → корень, base64 DER);
//       ошибка, если Keystore/StrongBox недоступен или устройство — эмулятор;
//     • sensorsAvailable — наличие accelerometer/gyroscope/magnetometer.
// Никаких новых зависимостей: только framework-API, сборка без NDK.
class MainActivity : FlutterActivity(), SensorEventListener {
    private var sensorManager: SensorManager? = null
    private var rotationSensor: Sensor? = null
    private var sink: EventChannel.EventSink? = null
    private var accuracy: Int = SensorManager.SENSOR_STATUS_ACCURACY_HIGH

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        val messenger = flutterEngine.dartExecutor.binaryMessenger

        MethodChannel(messenger, "kavery/display").setMethodCallHandler { call, result ->
            when (call.method) {
                "rotation" -> result.success(displayRotationCode())
                else -> result.notImplemented()
            }
        }

        MethodChannel(messenger, "kavery/integrity").setMethodCallHandler { call, result ->
            when (call.method) {
                "checkMockLocation" -> result.success(checkMockLocation())
                "generateKeyAttestation" -> {
                    val challengeHex = call.argument<String>("challengeHex") ?: ""
                    val payloadHashHex = call.argument<String>("payloadHashHex") ?: ""
                    try {
                        result.success(generateKeyAttestation(challengeHex, payloadHashHex))
                    } catch (e: Exception) {
                        result.error("keystore_error", e.message ?: "KeyStore/TEE недоступен", null)
                    }
                }
                "sensorsAvailable" -> result.success(sensorsAvailable())
                else -> result.notImplemented()
            }
        }

        EventChannel(messenger, "kavery/orientation").setStreamHandler(
            object : EventChannel.StreamHandler {
                override fun onListen(args: Any?, events: EventChannel.EventSink?) {
                    sink = events
                    val sm = sensorManager
                        ?: (getSystemService(SENSOR_SERVICE) as SensorManager).also {
                            sensorManager = it
                            rotationSensor = it.getDefaultSensor(Sensor.TYPE_ROTATION_VECTOR)
                        }
                    val sensor = rotationSensor
                    if (sensor == null) {
                        events?.error("no_sensor", "rotation vector unavailable", null)
                    } else {
                        sm.registerListener(this@MainActivity, sensor, SensorManager.SENSOR_DELAY_GAME)
                    }
                }

                override fun onCancel(args: Any?) {
                    rotationSensor?.let { sensorManager?.unregisterListener(this@MainActivity, it) }
                    sink = null
                }
            }
        )
    }

    private fun displayRotationCode(): Int = when (windowManager.defaultDisplay.rotation) {
        Surface.ROTATION_90 -> 1
        Surface.ROTATION_180 -> 2
        Surface.ROTATION_270 -> 3
        else -> 0
    }

    // ── Античит: mock location (ТЗ п.3.1) ──
    private fun checkMockLocation(): Map<String, Any> {
        val sources = mutableListOf<String>()
        var mock = false
        // 1) последняя локация всех провайдеров: isMock (API 31+) / isFromMockProvider.
        try {
            val lm = getSystemService(Context.LOCATION_SERVICE) as LocationManager
            for (provider in lm.allProviders) {
                val loc = try { lm.getLastKnownLocation(provider) } catch (_: SecurityException) { null } ?: continue
                val isMock = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) loc.isMock else loc.isFromMockProvider
                if (isMock) {
                    mock = true
                    sources.add("location:$provider")
                }
            }
        } catch (_: Exception) { /* радар живёт без этого признака */ }
        // 2) Settings.Secure.ALLOW_MOCK_LOCATION (до API 23; на новых — всегда 0).
        try {
            if (Settings.Secure.getInt(contentResolver, Settings.Secure.ALLOW_MOCK_LOCATION, 0) == 1) {
                mock = true
                sources.add("settings:allow_mock_location")
            }
        } catch (_: Exception) { }
        // 3) AppOpsManager.OPSTR_MOCK_LOCATION: MODE_ALLOWED — только если ИМЕННО ЭТО
        // приложение выбрано в «Выбор приложения для фиктивных местоположений».
        // MODE_ERRORED / MODE_IGNORED / MODE_DEFAULT — норма для обычного приложения
        // (операция ему не разрешена) и признаком подмены НЕ является.
        // Ранее MODE_ERRORED считался подменой → ложное срабатывание на каждом
        // устройстве без каких-либо приложений для подмены (403 mock_location).
        try {
            val appOps = getSystemService(Context.APP_OPS_SERVICE) as AppOpsManager
            val mode = appOps.checkOpNoThrow(
                AppOpsManager.OPSTR_MOCK_LOCATION,
                Process.myUid(),
                packageName
            )
            if (mode == AppOpsManager.MODE_ALLOWED) {
                mock = true
                sources.add("appops:mock_location")
            }
        } catch (_: Exception) { }
        return mapOf("mock" to mock, "sources" to sources)
    }

    // ── Античит: TEE-аттестация ключа (ТЗ п.2.1) ──
    private fun generateKeyAttestation(challengeHex: String, payloadHashHex: String): Map<String, Any> {
        if (challengeHex.isEmpty()) {
            throw IllegalArgumentException("пустой challenge")
        }
        if (isEmulator()) {
            throw IllegalStateException("эмулятор не поддерживается: требуется реальное устройство с TEE")
        }
        val challengeBytes = hexToBytes(challengeHex)
        val alias = "kavery-attest-${System.nanoTime()}"

        val kpg = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore")
        val spec = KeyGenParameterSpec.Builder(
            alias,
            KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_VERIFY
        )
            .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
            .setDigests(KeyProperties.DIGEST_SHA256)
            .setAttestationChallenge(challengeBytes)
            .setUserAuthenticationRequired(false)
            .build()
        kpg.initialize(spec)
        kpg.generateKeyPair()

        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val certs = ks.getCertificateChain(alias)
            ?: throw IllegalStateException("аттестационная цепочка пуста (TEE недоступен)")
        val certChain = certs.map { Base64.encodeToString(it.encoded, Base64.NO_WRAP) }

        // Подпись сообщения "challenge_hex|payload_hash_hex" приватным TEE-ключом
        // — сервер проверяет её листовым сертификатом цепочки как
        // ECDSA(SHA256(message)).
        //
        // ВАЖНО (полевой баг CI #104, APK #103/4de2aa0 — device_signature_invalid
        // на живом телефоне при зелёном CI): в sig.update() уходят БАЙТЫ СООБЩЕНИЯ,
        // а НЕ готовый SHA-256. Алгоритм «SHA256withECDSA» хеширует вход SHA-256
        // сам ровно один раз. Раньше сюда передавали уже посчитанный digest —
        // Keystore хешировал его ВТОРОЙ раз, подпись была
        // ECDSA(SHA256(SHA256(message))) и сервер отвергал её всегда (серверные
        // фикстуры подписывали одинарным хешем — тесты не ловили).
        // Кодировка UTF-8 — ровно как []byte(msg) на Go-сервере.
        val message = "$challengeHex|$payloadHashHex"
        val sig = Signature.getInstance("SHA256withECDSA")
        sig.initSign(ks.getKey(alias, null) as PrivateKey)
        sig.update(message.toByteArray(Charsets.UTF_8))
        val signature = sig.sign()

        // Одноразовый ключ: сразу удаляем — приватный материал не живёт дольше подачи.
        ks.deleteEntry(alias)

        return mapOf(
            "certChain" to certChain,
            "signatureBase64" to Base64.encodeToString(signature, Base64.NO_WRAP)
        )
    }

    // ── Античит: датчики (ТЗ п.3.1) ──
    private fun sensorsAvailable(): Boolean {
        val sm = getSystemService(Context.SENSOR_SERVICE) as SensorManager
        val acc = sm.getDefaultSensor(Sensor.TYPE_ACCELEROMETER) != null
        val gyro = sm.getDefaultSensor(Sensor.TYPE_GYROSCOPE) != null
        val mag = sm.getDefaultSensor(Sensor.TYPE_MAGNETIC_FIELD) != null
        return acc && gyro && mag
    }

    private fun isEmulator(): Boolean {
        val fp = Build.FINGERPRINT.lowercase()
        val model = Build.MODEL.lowercase()
        val product = Build.PRODUCT.lowercase()
        return fp.contains("generic") || fp.contains("emulator") ||
            model.contains("emulator") || model.contains("sdk") ||
            model.contains("android sdk built for") || product.contains("sdk") ||
            product.contains("emulator") || Build.HARDWARE.lowercase().contains("goldfish") ||
            Build.HARDWARE.lowercase().contains("ranchu")
    }

    private fun hexToBytes(hexStr: String): ByteArray {
        // Срезаем ТОЛЬКО явный префикс «0x». Полевой баг CI #96: раньше
        // trimStart('0', 'x') срезал все ВЕДУЩИЕ НУЛИ, а не только префикс —
        // nonce, начинающийся с нибблы 0 (каждый 16-й challenge), терял
        // символ → «challenge_hex: нечётная длина» при повторных попытках.
        val s0 = hexStr.trim().lowercase()
        val s = if (s0.startsWith("0x")) s0.substring(2) else s0
        require(s.length % 2 == 0) { "challenge_hex: нечётная длина (${s.length} символов)" }
        val out = ByteArray(s.length / 2)
        for (i in out.indices) {
            val hi = Character.digit(s[i * 2], 16)
            val lo = Character.digit(s[i * 2 + 1], 16)
            require(hi >= 0 && lo >= 0) { "challenge_hex: не hex" }
            out[i] = ((hi shl 4) or lo).toByte()
        }
        return out
    }

    override fun onSensorChanged(event: SensorEvent?) {
        val e = event ?: return
        if (e.sensor.type != Sensor.TYPE_ROTATION_VECTOR) return
        val m = HashMap<String, Any>(5)
        m["x"] = if (e.values.size > 0) e.values[0].toDouble() else 0.0
        m["y"] = if (e.values.size > 1) e.values[1].toDouble() else 0.0
        m["z"] = if (e.values.size > 2) e.values[2].toDouble() else 0.0
        m["w"] = if (e.values.size > 3) e.values[3].toDouble() else 0.0 // 0 → вычислим в Dart
        m["accuracy"] = accuracy
        sink?.success(m)
    }

    override fun onAccuracyChanged(sensor: Sensor?, accuracy: Int) {
        if (sensor?.type == Sensor.TYPE_ROTATION_VECTOR) this.accuracy = accuracy
    }

    override fun onDestroy() {
        rotationSensor?.let { sensorManager?.unregisterListener(this@MainActivity, it) }
        super.onDestroy()
    }
}
