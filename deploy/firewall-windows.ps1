# Разрешает входящие TCP-подключения к панели Game Tester (порт 8090) — только в ЧАСТНОЙ сети и только
# из ЛОКАЛЬНОЙ ПОДСЕТИ (устройства за тем же роутером). Брандмауэр не отключается, доступа из интернета нет.
# Запускать в PowerShell от имени администратора:
#   powershell -ExecutionPolicy Bypass -File deploy\firewall-windows.ps1

$ErrorActionPreference = 'Stop'
$name = 'Game Tester — панель, TCP 8090 (локальная сеть)'

# Повторный запуск не плодит дубликаты.
Get-NetFirewallRule -DisplayName $name -ErrorAction SilentlyContinue | Remove-NetFirewallRule

New-NetFirewallRule -DisplayName $name -Direction Inbound -Action Allow -Protocol TCP -LocalPort 8090 `
    -Profile Private -RemoteAddress LocalSubnet | Out-Null
Write-Host "Правило добавлено: $name" -ForegroundColor Green

# Правило работает только в частной сети: проверьте, что подключение к роутеру — «Частная».
Write-Host "`nПрофили сетей (нужно Private у подключения к роутеру):"
Get-NetConnectionProfile | Format-Table InterfaceAlias, Name, NetworkCategory -AutoSize
Write-Host "Если у вашего подключения Public — сделайте его частным (подставьте своё InterfaceAlias):"
Write-Host "  Set-NetConnectionProfile -InterfaceAlias 'Ethernet' -NetworkCategory Private"

# Правила «Блокировать» сильнее разрешающих: если при первом запуске в окне Windows нажали «Отмена»,
# Windows могла создать запрет для gametest.exe — покажем такие правила (сами не удаляем).
$block = Get-NetFirewallApplicationFilter -ErrorAction SilentlyContinue |
    Where-Object { $_.Program -like '*gametest*' } | Get-NetFirewallRule |
    Where-Object { $_.Direction -eq 'Inbound' -and $_.Action -eq 'Block' }
if ($block) {
    Write-Host "`nВНИМАНИЕ: есть запрещающие правила для gametest — они перекрывают разрешение:" -ForegroundColor Yellow
    $block | Format-Table DisplayName, Profile, Enabled -AutoSize
    Write-Host "Удалить их: Get-NetFirewallRule -DisplayName '<имя из списка>' | Remove-NetFirewallRule"
}
