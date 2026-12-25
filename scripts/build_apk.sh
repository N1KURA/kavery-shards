#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════
# Сборка APK Kavery Shards MVP-1 на своём компьютере (macOS/Linux).
# Что нужно УЖЕ установленным (см. README_USER.md, раздел 1):
#   • Flutter (команда flutter доступна) или переменная FLUTTER_HOME
#   • Android SDK (ANDROID_HOME) — ставится Android Studio
#   • Java 17+ (JAVA_HOME) — ставится вместе с Android Studio
# Итог: client/build/app/outputs/flutter-apk/app-release.apk (+ .sha256)
# ═══════════════════════════════════════════════════════════════════════════
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT/client"

# Flutter: из PATH или из FLUTTER_HOME
if ! command -v flutter >/dev/null 2>&1; then
  for CAND in "${FLUTTER_HOME:-}" "${FLUTTER_ROOT:-}" "$HOME/dev/flutter" "$HOME/flutter" "/opt/flutter"; do
    [ -n "$CAND" ] && [ -x "$CAND/bin/flutter" ] && export PATH="$CAND/bin:$PATH" && break
  done
fi
command -v flutter >/dev/null 2>&1 || {
  echo "✗ Flutter не найден. Установи по README_USER.md (1.2, шаг 2) и открой новое окно терминала."; exit 1; }
export FLUTTER_SUPPRESS_ANALYTICS=true
flutter --version --suppress-analytics

# Java: из JAVA_HOME (если задана) — как у Android Studio по умолчанию
if [ -n "${JAVA_HOME:-}" ]; then export PATH="$JAVA_HOME/bin:$PATH"; fi

echo "[1/4] платформенные обёртки Android (недостающие файлы добавляются сами)"
flutter create --project-name kavery_shards --org app.kavery.shards --platforms android . --suppress-analytics

echo "[2/4] зависимости Flutter"
flutter pub get --suppress-analytics

echo "[3/4] предзагрузка android-артефактов"
# SKIP_PRECACHE=1 — на машинах с малым диском (flutter build докачает нужное сам).
[ "${SKIP_PRECACHE:-0}" = "1" ] || flutter precache --android --suppress-analytics

echo "[4/4] сборка APK (release, arm64; подпись debug-ключом — для пилота)"
# APK_MODE=debug — быстрая сборка без R8/strip (например, если NDK не установлен:
# release-шаг strip требует llvm-strip из Android NDK).
MODE="${APK_MODE:-release}"
# Адрес сервера больше НЕ обязан быть вшит: он вводится в онбординге/настройках
# приложения и хранится в secure_storage. SHARDS_URL здесь — только fallback.
# Если всё же нужно вшить: SHARDS_URL=http://92.242.61.243:8080 ./build_apk.sh
# (WS-адрес вычисляется в приложении сам: http→ws, https→wss, + /ws)
DEFINES=(--dart-define=SHARDS_URL="${SHARDS_URL:-http://92.242.61.243:8080}")
flutter build apk --"$MODE" --target-platform android-arm64 --suppress-analytics "${DEFINES[@]}"

OUT="$ROOT/client/build/app/outputs/flutter-apk"
echo "--- APK ---"
ls -la "$OUT"
( cd "$OUT" && sha256sum "app-$MODE.apk" > "app-$MODE.apk.sha256" && cat "app-$MODE.apk.sha256" )
echo "APK_BUILD_DONE: $OUT/app-$MODE.apk"
