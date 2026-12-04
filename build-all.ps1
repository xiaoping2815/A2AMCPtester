# 双平台一键构建（Windows + macOS arm64）
#
# 背景：Wails 在 Windows 上无法交叉编译 macOS（需要 macOS SDK / Cocoa，
#       官方明确 "Crosscompiling to Mac not currently supported"）。
# 因此本脚本采用：
#   1. 本地直接编译 Windows 产物
#   2. 推送代码后用 GitHub Actions 的 macOS runner 编译 macOS 产物
#   3. 从 Actions Artifacts 下载 macOS 产物，与 Windows 产物汇总到同一目录
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File build-all.ps1
#   powershell -ExecutionPolicy Bypass -File build-all.ps1 -SkipMac      # 只出 Windows
#   powershell -ExecutionPolicy Bypass -File build-all.ps1 -SkipPush     # 不推送，仅本地构建

param(
    [switch]$SkipMac,
    [switch]$SkipPush,
    [string]$OutDir = "dist"
)

$ErrorActionPreference = "Stop"
$AppName = "a2amcp-tester"
$Root = $PSScriptRoot
Set-Location $Root

$WailsExe = Join-Path $env:USERPROFILE "go\bin\wails.exe"
if (-not (Test-Path $WailsExe)) { $WailsExe = "wails" }

function Step($msg) { Write-Host "`n==> $msg" -ForegroundColor Cyan }
function Ok($msg)   { Write-Host "    [OK] $msg" -ForegroundColor Green }
function Warn($msg) { Write-Host "    [!] $msg" -ForegroundColor Yellow }

# ─── 0. 环境检查 ───────────────────────────────────────────────────────────
Step "检查环境"
$goVer = (go version) 2>&1
if ($LASTEXITCODE -ne 0) { throw "未找到 Go，请先安装" }
Ok $goVer
if (-not (Test-Path $WailsExe)) { throw "未找到 wails，请先执行 go install github.com/wailsapp/wails/v2/cmd/wails@latest" }
Ok (& $WailsExe version 2>&1 | Select-Object -First 1)

$branch = (git rev-parse --abbrev-ref HEAD).Trim()
$commit = (git rev-parse --short HEAD).Trim()
Ok "分支 $branch / 提交 $commit"

# ─── 1. 自检：静态检查 + 单元测试 ──────────────────────────────────────────
Step "静态检查 (go vet)"
go vet ./...
if ($LASTEXITCODE -ne 0) { throw "go vet 未通过，终止构建" }
Ok "vet 通过"

Step "单元测试"
go test ./... 2>&1 | Select-Object -Last 3
if ($LASTEXITCODE -ne 0) { throw "测试未通过，终止构建" }
Ok "测试通过"

# ─── 2. 构建 Windows ───────────────────────────────────────────────────────
Step "构建 Windows (amd64)"

# 运行中的程序会锁住 build/bin 下的文件，导致构建失败，先检查
$running = Get-Process -Name $AppName -ErrorAction SilentlyContinue
if ($running) {
    Warn "检测到 $($running.Count) 个正在运行的 $AppName 进程（Pid: $($running.Id -join ', ')）"
    Warn "构建需替换 build/bin 下的文件，请先关闭程序后重试。"
    throw "有实例正在运行，无法构建"
}

& $WailsExe build -platform windows/amd64 -clean
if ($LASTEXITCODE -ne 0) { throw "Windows 构建失败" }
$winSrc = Join-Path $Root "build\bin\$AppName.exe"
if (-not (Test-Path $winSrc)) { throw "未生成 $winSrc" }
Ok ("Windows 产物: {0:N1} MB" -f ((Get-Item $winSrc).Length / 1MB))

# ─── 3. 汇总目录 ───────────────────────────────────────────────────────────
$outPath = Join-Path $Root $OutDir
New-Item -ItemType Directory -Path $outPath -Force | Out-Null

$winDst = Join-Path $outPath "$AppName-windows-amd64.exe"
Copy-Item $winSrc $winDst -Force
Ok "已复制到 $winDst"

if ($SkipMac) {
    Warn "已跳过 macOS（-SkipMac）"
    Write-Host "`n完成。产物目录: $outPath" -ForegroundColor Green
    exit 0
}

# ─── 4. 推送触发 macOS 云构建 ──────────────────────────────────────────────
if (-not $SkipPush) {
    Step "推送代码到 GitHub（触发 macOS 云构建）"
    $dirty = (git status --porcelain)
    if ($dirty) {
        Warn "存在未提交改动，先提交"
        git add -A
        git commit -m "build: 双平台构建 ($(Get-Date -Format 'yyyy-MM-dd HH:mm'))" | Out-Null
    }
    git push origin $branch
    if ($LASTEXITCODE -ne 0) { throw "推送失败，请检查网络/代理" }
    Ok "已推送"
} else {
    Warn "已跳过推送（-SkipPush）"
}

# ─── 5. 等待 macOS 构建并下载产物 ──────────────────────────────────────────
Step "等待 GitHub Actions 的 macOS 构建"
$repo = "xiaoping2815/A2AMCPtester"
$api = "https://api.github.com/repos/$repo"
$headers = @{ "Accept" = "application/vnd.github+json"; "User-Agent" = "build-all" }
$token = $env:GH_TOKEN
if ($token) { $headers["Authorization"] = "Bearer $token" }

$runId = $null
$deadline = (Get-Date).AddMinutes(25)
Write-Host "    轮询运行状态…" -NoNewline
while ((Get-Date) -lt $deadline) {
    try {
        $runs = Invoke-RestMethod -Uri "$api/actions/runs?branch=$branch&per_page=5" -Headers $headers -TimeoutSec 25
        $run = $runs.workflow_runs | Where-Object { $_.head_sha -like "$commit*" -or $_.head_branch -eq $branch } | Select-Object -First 1
        if ($run) {
            $runId = $run.id
            if ($run.status -eq "completed") {
                Write-Host ""
                if ($run.conclusion -ne "success") {
                    Warn "macOS 构建失败：$($run.conclusion)"
                    Warn "请到 https://github.com/$repo/actions/runs/$($run.id) 查看日志"
                    break
                }
                Ok "macOS 构建成功 (run $runId)"
                break
            }
        }
        Write-Host "." -NoNewline
    } catch {
        Write-Host "." -NoNewline
    }
    Start-Sleep -Seconds 15
}
Write-Host ""

if (-not $runId) {
    Warn "未获取到构建运行，跳过 macOS 下载"
    Warn "可手动到 https://github.com/$repo/actions 下载 Artifacts"
    Write-Host "`n完成（仅 Windows）。产物目录: $outPath" -ForegroundColor Yellow
    exit 0
}

Step "下载 macOS 产物 (Artifacts)"
$arts = Invoke-RestMethod -Uri "$api/actions/runs/$runId/artifacts" -Headers $headers -TimeoutSec 25
$macArt = $arts.artifacts | Where-Object { $_.name -like "*macOS*" } | Select-Object -First 1
if (-not $macArt) {
    Warn "该次运行没有 macOS artifact"
} else {
    $zipPath = Join-Path $env:TEMP "mac-artifact-$runId.zip"
    # artifact 下载需要认证；无 token 时只能提示手动下载
    if ($token) {
        $dlHeaders = @{ "Accept" = "application/vnd.github+json"; "Authorization" = "Bearer $token" }
        Invoke-WebRequest -Uri $macArt.archive_download_url -Headers $dlHeaders -OutFile $zipPath -TimeoutSec 180
        Expand-Archive -Path $zipPath -DestinationPath $outPath -Force
        Remove-Item $zipPath -Force
        Ok "macOS 产物已解压到 $outPath"
    } else {
        Warn "未设置 GH_TOKEN，无法自动下载私有 artifact"
        Warn "请手动下载: https://github.com/$repo/actions/runs/$runId"
        if ($IsMacOS -or $env:OS -ne "Windows_NT") { }
        $pubUrl = "https://github.com/$repo/actions/runs/$runId"
        Warn "或安装 gh CLI 后执行: gh run download $runId -n a2amcp-tester-macOS -D $outPath"
        # 尝试用 gh（若已安装）
        $gh = Get-Command gh -ErrorAction SilentlyContinue
        if ($gh) {
            gh run download $runId -n a2amcp-tester-macOS -D $outPath
            if ($LASTEXITCODE -eq 0) { Ok "已通过 gh CLI 下载" } else { Warn "gh 下载失败" }
        }
    }
}

# ─── 6. 汇总 ───────────────────────────────────────────────────────────────
Step "构建结果"
Get-ChildItem $outPath -File | ForEach-Object {
    Write-Host ("    {0,-46} {1,8:N1} MB" -f $_.Name, ($_.Length / 1MB))
}
Write-Host "`n产物目录: $outPath" -ForegroundColor Green
