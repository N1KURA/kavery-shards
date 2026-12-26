package app.kavery.shards.kavery_shards

import android.hardware.Sensor
import android.hardware.SensorEvent
import android.hardware.SensorEventListener
import android.hardware.SensorManager
import android.view.Surface
import io.flutter.embedding.android.FlutterActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodChannel

// MainActivity + два канала для радара (ТЗ «Компас: fused orientation /
// rotation vector с tilt-компенсацией, проверка accuracy»):
//   MethodChannel «kavery/display» — поворот дисплея (Surface.ROTATION_* →
//     0..3) для пересчёта «вперёд экрана» в portrait/landscape;
//   EventChannel «kavery/orientation» — поток TYPE_ROTATION_VECTOR (фьюзд
//     сенсор Android: tilt-компенсация внутри, не сырой магнитометр):
//     {x, y, z, w, accuracy} — кватернион поворота + accuracy сенсора
//     (SENSOR_STATUS_*: 0 UNRELIABLE, 1 LOW, 2 MEDIUM, 3 HIGH).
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
        rotationSensor?.let { sensorManager?.unregisterListener(this, it) }
        super.onDestroy()
    }
}
