// Контракт trace_hash (ТЗ п.5): SHA256(canonical_json(sensor_trace)) клиента
// обязан совпадать БАЙТ-В-БАЙТ с серверной attestation.TraceHash
// (json.Marshal model.SensorSample → SHA-256).
//
// Эталон сгенерирован сервером (go run) на ту же фиксированную трассу:
//   hash: 7f6ec5fd65331d72503baf48a83fcacd2f1e4def3d80335ddcb4cd419675d500
import 'package:flutter_test/flutter_test.dart';
import 'package:kavery_shards/models.dart';

/// Фиксированная трасса (числа подобраны так, чтобы проверить граничные
/// форматы: целые — без «.0», дробные — кратчайшее представление).
List<TracePoint> fixedTrace() => const [
      TracePoint(tMs: 0, lat: 55.7501, lng: 37.6182, accuracyM: 8, accM: 9.8, gyroM: 0.05, magM: 47.5, headingDeg: 359.5),
      TracePoint(tMs: 250, lat: 55.7502, lng: 37.6182, accuracyM: 8.5, accM: 10.2, gyroM: 0.0625, magM: 48.25, headingDeg: 0.5),
      TracePoint(tMs: 500, lat: 55.7503, lng: 37.6183, accuracyM: 9, accM: 11.05, gyroM: 0.0777, magM: 49.125, headingDeg: 1.75),
    ];

void main() {
  test('canonicalJson точки — порядок/имена полей как у сервера', () {
    final p = fixedTrace()[0];
    expect(
      p.canonicalJson(),
      '{"t_ms":0,"lat":55.7501,"lng":37.6182,"accuracy_m":8,"acc_m":9.8,'
      '"gyro_m":0.05,"mag_m":47.5,"heading_deg":359.5}',
    );
    // Целые значения без «.0» (Go: 8 → "8", не "8.0").
    final p2 = fixedTrace()[2];
    expect(p2.canonicalJson(), contains('"accuracy_m":9,'));
    expect(p2.canonicalJson(), isNot(contains('9.0')));
  });

  test('trace_hash совпадает с серверным SHA256(canonical_json)', () {
    expect(traceHashOf(fixedTrace()),
        '7f6ec5fd65331d72503baf48a83fcacd2f1e4def3d80335ddcb4cd419675d500');
  });

  test('trace_hash стабилен и чувствителен к изменению точки', () {
    final t1 = traceHashOf(fixedTrace());
    final t2 = traceHashOf(fixedTrace());
    expect(t1, t2, reason: 'одинаковая трасса → одинаковый хеш');
    final changed = [
      const TracePoint(tMs: 0, lat: 55.7501, lng: 37.6182, accuracyM: 8, accM: 9.8, gyroM: 0.05, magM: 47.5, headingDeg: 359.5),
      const TracePoint(tMs: 250, lat: 55.7502, lng: 37.6182, accuracyM: 8.5, accM: 10.2, gyroM: 0.0625, magM: 48.25, headingDeg: 0.5),
      const TracePoint(tMs: 500, lat: 55.7503, lng: 37.6183, accuracyM: 9, accM: 11.05, gyroM: 0.0777, magM: 49.125, headingDeg: 1.76),
    ];
    expect(traceHashOf(changed), isNot(t1),
        reason: 'изменение heading на 0.01° меняет хеш (связь подписи и трассы)');
  });

  test('toJson отправляет все поля серверного формата', () {
    final j = fixedTrace()[0].toJson();
    expect(j.keys, containsAll(
        ['t_ms', 'lat', 'lng', 'accuracy_m', 'acc_m', 'gyro_m', 'mag_m', 'heading_deg']));
    expect(j['t_ms'], 0);
    expect(j['heading_deg'], 359.5);
  });
}
