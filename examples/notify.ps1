# 放到 PowerShell 配置文件里，或直接当脚本用
# 用法：Send-Notify -Title "备份完成" -Message "24GB 已同步" -Priority 5

$script:NotifyUrl   = "http://192.168.1.10:8080"   # 改成你的地址
$script:NotifyToken = "填应用令牌"

function Send-Notify {
    param(
        [Parameter(Mandatory = $true)][string]$Title,
        [string]$Message = "",
        [ValidateRange(0, 10)][int]$Priority = 0,
        [string]$Url = ""
    )
    $body = @{ title = $Title; message = $Message; priority = $Priority }
    if ($Url) { $body.extras = @{ url = $Url } }
    try {
        Invoke-RestMethod -Method Post -Uri "$script:NotifyUrl/message" `
            -Headers @{ "X-Gotify-Key" = $script:NotifyToken } `
            -ContentType "application/json; charset=utf-8" `
            -Body ([Text.Encoding]::UTF8.GetBytes(($body | ConvertTo-Json -Compress))) | Out-Null
    } catch {
        Write-Warning "通知发送失败: $($_.Exception.Message)"
    }
}