@echo off
chcp 65001 >nul
rem WARP для gametest на Windows: режим прокси socks5://127.0.0.1:40000.
rem Через WARP идёт только браузер тестера (галочка «Через WARP»), остальной трафик Windows — как обычно.
rem Сначала поставьте Cloudflare WARP: https://one.one.one.one/  или  winget install Cloudflare.Warp

set W="%ProgramFiles%\Cloudflare\Cloudflare WARP\warp-cli.exe"
if not exist %W% (
  echo Не найден warp-cli.exe — установите Cloudflare WARP и запустите скрипт снова.
  exit /b 1
)
rem Режим прокси ставим ДО подключения, иначе WARP завернёт в туннель весь трафик компьютера.
%W% --accept-tos registration new 2>nul
%W% --accept-tos mode proxy
%W% --accept-tos proxy port 40000
%W% --accept-tos connect
timeout /t 5 >nul
%W% --accept-tos status
echo.
echo Если выше «Connected» — перезапускать тестер не нужно: галочка «Через WARP» появится в панели сама.
