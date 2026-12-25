@echo off
rem ═════════════════════════════════════════════════════════════════════════
rem Сборка APK Kavery Shards MVP-1 на своём компьютере (Windows).
rem Что нужно УЖЕ установленным (см. README_USER.md, раздел 1.2):
rem   - Flutter (команда flutter доступна в новом окне cmd)
rem   - Android SDK (ставится вместе с Android Studio)
rem   - Java 17+ (ставится вместе с Android Studio / Adoptium)
rem Итог: client\build\app\outputs\flutter-apk\app-release.apk
rem ═════════════════════════════════════════════════════════════════════════
setlocal
cd /d "%~dp0..\client"

where flutter >nul 2>&1
if errorlevel 1 (
  echo [X] Flutter не найден. Установи по README_USER.md ^(раздел 1.2, шаг 2^),
  echo     открой НОВОЕ окно cmd и запусти этот скрипт снова.
  pause
  exit /b 1
)
set FLUTTER_SUPPRESS_ANALYTICS=true
flutter --version --suppress-analytics

echo [1/4] платформенные обёртки Android ^(недостающие файлы добавляются сами^)
flutter create --project-name kavery_shards --org app.kavery.shards --platforms android . --suppress-analytics

echo [2/4] зависимости Flutter
flutter pub get --suppress-analytics

echo [3/4] предзагрузка android-артефактов
flutter precache --android --suppress-analytics

echo [4/4] сборка APK ^(release, arm64; подпись debug-ключом — для пилота^)
rem Адрес сервера НЕ обязан быть вшит: вводится в онбординге/настройках
rem приложения (secure storage). SHARDS_URL ниже — только fallback.
rem   set SHARDS_URL=http://92.242.61.243:8080  (WS вычисляется в приложении сам)
if "%SHARDS_URL%"=="" set "SHARDS_URL=http://92.242.61.243:8080"
if "%APK_MODE%"=="" set "APK_MODE=release"
rem APK_MODE=debug — быстрая сборка без R8/strip ^(например, если NDK не установлен:
rem release-шаг strip требует llvm-strip из Android NDK^).
flutter build apk --%APK_MODE% --target-platform android-arm64 --suppress-analytics --dart-define=SHARDS_URL=%SHARDS_URL%

echo --- APK ---
dir /b build\app\outputs\flutter-apk\
certutil -hashfile build\app\outputs\flutter-apk\app-%APK_MODE%.apk SHA256 > build\app\outputs\flutter-apk\app-%APK_MODE%.apk.sha256
type build\app\outputs\flutter-apk\app-%APK_MODE%.apk.sha256
echo APK_BUILD_DONE: %cd%\build\app\outputs\flutter-apk\app-%APK_MODE%.apk
pause
