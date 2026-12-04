# 本机链上联调：起 anvil → 部署 AccessControl → 起网关 → 验证"权限由合约裁决"
#
# 依赖：foundry（anvil / forge / cast）、go、本仓库源码。
# 不需要 FISCO BCOS 节点：合约是普通 Solidity，网关只发标准 JSON-RPC eth_call，
# 因此任意 EVM 节点（anvil / Hardhat / FISCO BCOS 的 EVM 兼容 RPC）都能跑通。
#
# 用法：
#   pwsh -ExecutionPolicy Bypass -File scripts/chain-e2e.ps1
#   pwsh -ExecutionPolicy Bypass -File scripts/chain-e2e.ps1 -AnvilPort 8545 -GatewayPort 8091

[CmdletBinding()]
param(
    [int]$AnvilPort = 8545,
    [int]$GatewayPort = 8091,
    [string]$WorkDir = (Join-Path $env:TEMP 'chainwise-e2e'),
    # 可选：指定本地 solc 可执行文件，跳过 svm 自动下载。
    # 受限网络 / 受限文件权限的环境里，svm 装 solc 会失败，此时传这个参数即可。
    [string]$SolcPath = ''
)

$ErrorActionPreference = 'Stop'

function Require-Tool([string]$Name, [string]$Hint) {
    if (-not (Get-Command $Name -ErrorAction SilentlyContinue)) {
        throw "missing '$Name' in PATH. $Hint"
    }
}

Require-Tool 'anvil' 'Install Foundry: https://book.getfoundry.sh/getting-started/installation'
Require-Tool 'forge' 'Install Foundry: https://book.getfoundry.sh/getting-started/installation'
Require-Tool 'cast'  'Install Foundry: https://book.getfoundry.sh/getting-started/installation'
Require-Tool 'go'    'Install Go 1.21+'

$repoRoot = Split-Path -Parent $PSScriptRoot
$chainDir = Join-Path $repoRoot 'chain'
$backDir  = Join-Path $repoRoot 'backend'

$outDir  = Join-Path $WorkDir 'out'
$cfgPath = Join-Path $WorkDir 'config.yaml'
$exePath = Join-Path $WorkDir 'server.exe'
New-Item -ItemType Directory -Force -Path $WorkDir, $outDir | Out-Null

# build 产物放到工作区外：仓库目录可能只读（CI 检出、容器挂载等）。
$env:FOUNDRY_OUT = $outDir
$env:FOUNDRY_CACHE_PATH = (Join-Path $WorkDir 'cache')

# anvil 的默认第 0 个账户，私钥是公开的测试私钥（绝不可用于真实资产）。
$deployerKey = '0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80'
$deployer    = '0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266'
$demoPass    = 'e2e-demo-password'
$authSecret  = 'e2e-signing-secret'

$anvil = $null
$server = $null

# 启动后台进程并把输出重定向到日志文件。
#
# 不用 Start-Process：在非交互会话（CI、无桌面的服务进程）里，
# -WindowStyle Hidden 需要一个可用的窗口站，创建进程可能直接失败或挂住。
# 这里用 cmd + 重定向：既能拿到日志，也不依赖交互桌面。
function Start-BackgroundProcess([string]$Exe, [string]$Arguments, [string]$LogFile) {
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $env:ComSpec
    $psi.Arguments = "/c """"$Exe"" $Arguments > ""$LogFile"" 2>&1"""
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    return [System.Diagnostics.Process]::Start($psi)
}

function Stop-BackgroundProcess($Process) {
    if ($Process -and -not $Process.HasExited) {
        # /T 连子进程一起杀：cmd 包了一层，只杀 cmd 会把真正的服务进程留下。
        & taskkill /T /F /PID $Process.Id 2>$null | Out-Null
    }
}

function Wait-Rpc([string]$Url, [int]$Seconds = 20) {
    $deadline = (Get-Date).AddSeconds($Seconds)
    while ((Get-Date) -lt $deadline) {
        try {
            $body = '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'
            $r = Invoke-RestMethod -Uri $Url -Method Post -ContentType 'application/json' -Body $body -TimeoutSec 3
            if ($r.result) { return }
        } catch {
            Start-Sleep -Milliseconds 300
        }
    }
    throw "anvil did not become ready on $Url"
}

function Wait-Http([string]$Url, [int]$Seconds = 20) {
    $deadline = (Get-Date).AddSeconds($Seconds)
    while ((Get-Date) -lt $deadline) {
        try {
            $r = Invoke-RestMethod -Uri $Url -TimeoutSec 3
            if ($r.code -eq 0) { return }
        } catch {
            Start-Sleep -Milliseconds 300
        }
    }
    throw "gateway did not become ready on $Url"
}

function Invoke-Json([string]$Url, [hashtable]$Headers, $Payload) {
    # 必须显式按 UTF-8 编码：PowerShell 5.1 对字符串 body 默认按本地代码页发送，
    # 中文角色名会被服务端解成乱码，导致"角色未知"，看起来像服务端的 bug。
    $bytes = [System.Text.Encoding]::UTF8.GetBytes(($Payload | ConvertTo-Json -Compress))
    return Invoke-RestMethod -Uri $Url -Method Post -Headers $Headers `
        -ContentType 'application/json; charset=utf-8' -Body $bytes -TimeoutSec 20
}

# 运行外部命令并只取 stdout。
#
# PowerShell 5.1 会把原生命令的 stderr 变成 ErrorRecord；本脚本设了
# ErrorActionPreference=Stop，forge 的编译警告会直接中断脚本（退出码其实是 0）。
# 因此这里临时放宽容错，只以退出码判断成败。
function Invoke-Native([string]$Exe, [string[]]$Arguments, [switch]$AllStreams) {
    $old = $ErrorActionPreference
    $ErrorActionPreference = 'SilentlyContinue'
    try {
        $stdout = if ($AllStreams) {
            (& $Exe @Arguments 2>&1 | Out-String)
        } else {
            (& $Exe @Arguments 2>$null | Out-String)
        }
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $old
    }
    return [pscustomobject]@{ Code = $code; Text = $stdout }
}

try {
    Write-Host "[1/6] starting anvil on :$AnvilPort" -ForegroundColor Cyan
    $anvil = Start-BackgroundProcess 'anvil' "--port $AnvilPort --silent" (Join-Path $WorkDir 'anvil.log')
    try {
        Wait-Rpc "http://127.0.0.1:$AnvilPort"
    } catch {
        $logText = ''
        if (Test-Path (Join-Path $WorkDir 'anvil.log')) { $logText = Get-Content (Join-Path $WorkDir 'anvil.log') -Raw }
        throw "$_`n--- anvil.log ---`n$logText"
    }

    Write-Host "[2/6] compiling contracts" -ForegroundColor Cyan
    Push-Location $chainDir
    try {
        $buildArgs = @('build')
        if ($SolcPath) { $buildArgs += @('--use', $SolcPath) }
        $build = Invoke-Native 'forge' $buildArgs -AllStreams
        if ($build.Code -ne 0) {
            throw "forge build failed. If solc cannot be downloaded, pass -SolcPath <path-to-solc>. Output: $($build.Text)"
        }
    } finally {
        Pop-Location
    }

    $artifact = Join-Path $outDir 'AccessControl.sol\AccessControl.json'
    if (-not (Test-Path $artifact)) { throw "artifact not found: $artifact" }
    $raw = Get-Content $artifact -Raw
    $m = [regex]::Match($raw, '"bytecode":\{"object":"0x([0-9a-fA-F]+)"')
    if (-not $m.Success) { throw 'cannot parse bytecode from artifact' }

    $abi = Invoke-Native 'cast' @('abi-encode', 'constructor(uint256,uint256)', '60', '600')
    if ($abi.Code -ne 0 -or -not $abi.Text.Trim()) { throw "cast abi-encode failed: $($abi.Text)" }
    $constructorArgs = $abi.Text.Trim() -replace '^0x', ''

    Write-Host "[3/6] deploying AccessControl" -ForegroundColor Cyan
    $sendArgs = @(
        'send', '--rpc-url', "http://127.0.0.1:$AnvilPort",
        '--private-key', $deployerKey, '--json',
        '--create', ("0x" + $m.Groups[1].Value + $constructorArgs)
    )
    $sent = Invoke-Native 'cast' $sendArgs
    if ($sent.Code -ne 0) { throw "contract deployment failed: $($sent.Text)" }
    $receipt = $sent.Text | ConvertFrom-Json
    $contractAddr = $receipt.contractAddress
    if (-not $contractAddr) { throw 'deployment did not return a contract address' }
    Write-Host "      deployed at $contractAddr" -ForegroundColor Green

    Write-Host "[4/6] building gateway" -ForegroundColor Cyan
    Push-Location $backDir
    try {
        go build -o $exePath ./cmd/server
        if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
    } finally {
        Pop-Location
    }

    @"
server:
  port: $GatewayPort
  mode: release
database:
  dsn: "file:$( ($WorkDir -replace '\\','/') )/audit.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
  max_open_conns: 1
redis:
  addr: "127.0.0.1:6390"
  policy_cache_ttl_seconds: 60
rabbitmq:
  url: "amqp://guest:guest@127.0.0.1:5673/"
  exchange: "chainwise.reconciliation"
  queue: "node.hash.submit"
  routing_key: "hash.submit"
fisco:
  chain_id: 31337
  group_id: 1
  node_endpoint: "http://127.0.0.1:$AnvilPort"
  access_control_contract: "$contractAddr"
  compliance_policy_contract: "0x0000000000000000000000000000000000000002"
  reconciliation_contract: "0x0000000000000000000000000000000000000003"
  write_signer:
    # anvil 的账户是解锁的：由节点代签，私钥不进 Go 进程
    mode: "unlocked"
    from: "$deployer"
ai:
  base_url: "http://127.0.0.1:9999"
  llm_base_url: ""
security:
  ai_unavailable_policy: "degrade"
auth:
  secret: "$authSecret"
  token_ttl_seconds: 3600
demo:
  password: "$demoPass"
log:
  file: "$( ($WorkDir -replace '\\','/') )/app.log"
"@ | Set-Content -Path $cfgPath -Encoding UTF8

    Write-Host "[5/6] starting gateway on :$GatewayPort" -ForegroundColor Cyan
    $server = Start-BackgroundProcess $exePath "`"$cfgPath`"" (Join-Path $WorkDir 'app.log')
    try {
        Wait-Http "http://127.0.0.1:$GatewayPort/api/v1/health"
    } catch {
        $logText = ''
        if (Test-Path (Join-Path $WorkDir 'app.log')) { $logText = Get-Content (Join-Path $WorkDir 'app.log') -Raw }
        throw "$_`n--- app.log ---`n$logText"
    }

    Write-Host "[6/6] verifying decisions come from the contract" -ForegroundColor Cyan
    $login = Invoke-Json "http://127.0.0.1:$GatewayPort/api/auth/login" @{} `
        @{ username = 'admin'; password = $demoPass }
    $headers = @{ Authorization = "Bearer $($login.data.token)" }

    $allowed = Invoke-Json "http://127.0.0.1:$GatewayPort/api/gateway/access-test" $headers `
        @{ role = '风控审核员'; dataLevel = 'L3'; action = '查询'; userAddr = $deployer }
    $denied = Invoke-Json "http://127.0.0.1:$GatewayPort/api/gateway/access-test" $headers `
        @{ role = '风控审核员'; dataLevel = 'L2'; action = '查询'; userAddr = '0x00000000000000000000000000000000000000aa' }

    # 写路径：真的发一笔 registerUser 交易，再读回验证
    $newUser = '0x00000000000000000000000000000000000000b2'
    $registered = Invoke-Json "http://127.0.0.1:$GatewayPort/api/v1/permission/users" $headers `
        @{ address = $newUser; role = 2; data_level = 2 }

    $passStage = $allowed.data.stages[2]
    $blockStage = $denied.data.stages[2]

    $checks = @(
        @{ name = 'registered owner is allowed by contract'; ok = ($passStage.status -eq 'pass' -and $passStage.extra.decisionSource -eq 'contract') },
        @{ name = 'unknown address is denied by contract revert'; ok = ($blockStage.status -eq 'block' -and $blockStage.extra.decisionSource -eq 'contract') },
        @{ name = 'verdict follows the access-control stage'; ok = ($denied.data.verdict -eq 'block') },
        @{ name = 'registerUser wrote to chain and reads back'; ok = ($registered.data.role -eq 2 -and $registered.data.max_access_level -eq 2 -and $registered.data.active -eq $true -and $registered.data.address -eq $newUser) }
    )

    $failed = 0
    foreach ($c in $checks) {
        if ($c.ok) {
            Write-Host ("  [PASS] " + $c.name) -ForegroundColor Green
        } else {
            Write-Host ("  [FAIL] " + $c.name) -ForegroundColor Red
            $failed++
        }
    }

    if ($failed -gt 0) { throw "$failed check(s) failed" }
    Write-Host "`nE2E OK — decisions came from the deployed contract" -ForegroundColor Green
} finally {
    Stop-BackgroundProcess $server
    Stop-BackgroundProcess $anvil
}
