# End-to-end check of hull on Windows, run against a real hvi on the
# Windows Hypervisor Platform. Windows PowerShell 5.1.
#
# Usage:
#   windows-e2e.ps1 -Hull <hull.exe> -Hvi <hvi.exe> -Work <dir> [-Image <ref>] [-Phase All|Start|Finish]
#
# -Work holds the store, the sockets and the workspace share; it is created
# if missing. The script never writes outside it, except that hull creates
# the boot assets in the store under -Work.
#
# Phase Start boots the instances and the gateway, runs exec, and leaves
# them running. Phase Finish runs the workspace share, stops and removes the
# instances, stops the gateway and removes the image. All runs both, which
# is what a single long call needs.
# Each phase ends with one STEP line per check, and the script exits with the
# number of failed checks (0 when all pass).
#
# Every process the script starts is recorded in <Work>\pids.txt, with its
# kind. Cleanup ends the recorded processes whose image path is the hull or
# hvi path given here, and never by image name, so other programs on the
# same machine are left alone.

param(
    [Parameter(Mandatory = $true)] [string]$Hull,
    [Parameter(Mandatory = $true)] [string]$Hvi,
    [Parameter(Mandatory = $true)] [string]$Work,
    [string]$Image = 'public.ecr.aws/docker/library/alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc',
    [ValidateSet('All', 'Start', 'Finish')] [string]$Phase = 'All'
)

$ErrorActionPreference = 'Continue'
$script:fails = 0
$script:steps = 0

$Hull = (Resolve-Path -LiteralPath $Hull).Path
$Hvi = (Resolve-Path -LiteralPath $Hvi).Path
New-Item -ItemType Directory -Force -Path $Work | Out-Null
$Work = (Resolve-Path -LiteralPath $Work).Path
$env:HULL_HVI = $Hvi

$Store = Join-Path $Work 'store'
$RunDir = Join-Path $Work 'run'
$WsDir = Join-Path $Work 'ws'
$GwSock = Join-Path $RunDir 'gw.sock'
$GwApi = "$GwSock.api"
$PidFile = Join-Path $Work 'pids.txt'
New-Item -ItemType Directory -Force -Path $WsDir | Out-Null

# Runs hull against the store under -Work. Prints the output and returns the
# exit code and the output as one string.
function Invoke-Hull {
    param([string[]]$HullArgs)
    Write-Host "--- hull $($HullArgs -join ' ')"
    $out = & $Hull --store-dir $Store @HullArgs 2>&1 | ForEach-Object { "$_" }
    $code = $LASTEXITCODE
    foreach ($line in $out) { Write-Host "    $line" }
    Write-Host "    exit $code"
    return [pscustomobject]@{ Code = $code; Out = (@($out) -join "`n") }
}

# The same run without printing, for polling.
function Get-HullQuiet {
    param([string[]]$HullArgs)
    $out = & $Hull --store-dir $Store @HullArgs 2>&1 | ForEach-Object { "$_" }
    return [pscustomobject]@{ Code = $LASTEXITCODE; Out = (@($out) -join "`n") }
}

function Step {
    param([string]$Id, [string]$Name, [bool]$Ok, [string]$Detail)
    $script:steps++
    if ($Ok) {
        $verdict = 'PASS'
    } else {
        $verdict = 'FAIL'
        $script:fails++
    }
    $line = "STEP $Id $verdict $Name -- $Detail"
    Write-Host $line
    Add-Content -LiteralPath (Join-Path $Work 'steps.txt') -Value $line
}

# Polls hull logs of an instance until the pattern is there or the time is up.
function Wait-Log {
    param([string]$Name, [string]$Pattern, [int]$Secs)
    $deadline = (Get-Date).AddSeconds($Secs)
    while ((Get-Date) -lt $deadline) {
        $r = Get-HullQuiet @('logs', $Name)
        if ($r.Out -match [regex]::Escape($Pattern)) { return $true }
        Start-Sleep -Seconds 2
    }
    return $false
}

function Get-InstancePid {
    param([string]$Name)
    $f = Join-Path $Store "instances\$Name\state.json"
    if (Test-Path -LiteralPath $f) {
        return [int]((Get-Content -LiteralPath $f -Raw | ConvertFrom-Json).pid)
    }
    return 0
}

function Add-Record {
    param([string]$Kind, [int]$ProcId, [string]$Label)
    if ($ProcId -gt 0) { Add-Content -LiteralPath $PidFile -Value "$Kind|$ProcId|$Label" }
}

function Get-Recorded {
    param([string]$Kind, [string]$Label)
    if (-not (Test-Path -LiteralPath $PidFile)) { return 0 }
    foreach ($line in Get-Content -LiteralPath $PidFile) {
        $f = $line.Split('|')
        if ($f.Count -ge 3 -and $f[0] -eq $Kind -and $f[2] -eq $Label) { return [int]$f[1] }
    }
    return 0
}

# True when the process with this id is still there and runs the expected image.
function Test-Alive {
    param([int]$ProcId, [string]$ExpectPath)
    if ($ProcId -le 0) { return $false }
    $p = Get-Process -Id $ProcId -ErrorAction SilentlyContinue
    if (-not $p) { return $false }
    $path = $null
    try { $path = $p.Path } catch { return $false }
    return [bool]($path -and ($path -ieq $ExpectPath))
}

# Waits until the process is gone, or the time is up.
function Wait-Gone {
    param([int]$ProcId, [string]$ExpectPath, [int]$Secs)
    if ($ProcId -le 0) { return $false }
    $deadline = (Get-Date).AddSeconds($Secs)
    while ((Get-Date) -lt $deadline) {
        if (-not (Test-Alive $ProcId $ExpectPath)) { return $true }
        Start-Sleep -Milliseconds 500
    }
    return $false
}

# Ends every recorded process that still runs the image it was started from.
function Stop-Recorded {
    if (-not (Test-Path -LiteralPath $PidFile)) { return }
    foreach ($line in Get-Content -LiteralPath $PidFile) {
        $f = $line.Split('|')
        if ($f.Count -lt 3) { continue }
        $expect = $Hvi
        if ($f[0] -eq 'hull') { $expect = $Hull }
        if (Test-Alive ([int]$f[1]) $expect) {
            Write-Host "cleanup: stopping $($f[2]) pid $($f[1])"
            Stop-Process -Id ([int]$f[1]) -Force -ErrorAction SilentlyContinue
        }
    }
}

function Show-Remaining {
    Write-Host '=== hull and hvi processes that run from this work directory'
    Get-CimInstance Win32_Process | Where-Object {
        $_.Name -match '^(hvi|hull)\.exe$' -and $_.CommandLine -and $_.CommandLine.Contains($Work)
    } | ForEach-Object { Write-Host ("{0} {1} {2}" -f $_.ProcessId, $_.Name, $_.CommandLine) }
}

function Start-Phase {
    Write-Host "=== Start phase: hull $Hull, hvi $Hvi, work $Work"
    $r = Invoke-Hull @('assets', 'pull')
    Step 'S01' 'hull assets pull' ($r.Code -eq 0) "exit $($r.Code)"

    $r = Invoke-Hull @('pull', $Image)
    Step 'S02' 'hull pull of the image' ($r.Code -eq 0) "exit $($r.Code)"

    $r = Invoke-Hull @('images')
    Step 'S03' 'hull images lists the image' (($r.Code -eq 0) -and ($r.Out -match 'alpine')) "exit $($r.Code)"

    $cmdA = "trap 'echo GOT-TERM; exit 0' TERM; echo E2E-A-READY; while true; do sleep 1; done"
    $r = Invoke-Hull @('run', '-d', '--mem', '256', '--name', 'hullwin-e2e-a', $Image, '--', '/bin/sh', '-c', $cmdA)
    $ok = ($r.Code -eq 0)
    if ($ok) {
        Add-Record 'hvi' (Get-InstancePid 'hullwin-e2e-a') 'hullwin-e2e-a'
        $ok = Wait-Log 'hullwin-e2e-a' 'E2E-A-READY' 240
    }
    Step 'S04' 'run -d: first instance boots and its guest prints the marker' $ok "exit $($r.Code)"

    $cmdB = "echo E2E-B-READY; while true; do sleep 1; done"
    $r = Invoke-Hull @('run', '-d', '--mem', '256', '--name', 'hullwin-e2e-b', $Image, '--', '/bin/sh', '-c', $cmdB)
    $ok = ($r.Code -eq 0)
    if ($ok) {
        Add-Record 'hvi' (Get-InstancePid 'hullwin-e2e-b') 'hullwin-e2e-b'
        $ok = Wait-Log 'hullwin-e2e-b' 'E2E-B-READY' 240
    }
    Step 'S05' 'run -d: second instance on the same image boots' $ok "exit $($r.Code)"

    $r = Invoke-Hull @('ps')
    $ok = ($r.Code -eq 0) -and ($r.Out -match 'hullwin-e2e-a') -and ($r.Out -match 'hullwin-e2e-b')
    Step 'S06' 'ps lists both instances' $ok "exit $($r.Code)"

    $r = Invoke-Hull @('inspect', 'hullwin-e2e-a')
    $ok = ($r.Code -eq 0) -and ($r.Out -match 'hvi\.exe') -and ($r.Out -notmatch '--no-sandbox')
    Step 'S07' 'inspect shows the hvi command line without --no-sandbox' $ok "exit $($r.Code)"

    $execOk = $false
    $r = $null
    $deadline = (Get-Date).AddSeconds(180)
    while (-not $execOk -and (Get-Date) -lt $deadline) {
        $r = Get-HullQuiet @('exec', 'hullwin-e2e-a', '--', '/bin/sh', '-c', 'echo EXEC-OK; exit 7')
        if ($r.Out -match 'EXEC-OK') { $execOk = $true } else { Start-Sleep -Seconds 3 }
    }
    Write-Host "--- hull exec hullwin-e2e-a -- /bin/sh -c 'echo EXEC-OK; exit 7' (last try)"
    Write-Host "    $($r.Out)"
    Write-Host "    exit $($r.Code)"
    Step 'S08' 'exec: guest output, and the guest exit code is hull exit code' ($execOk -and ($r.Code -eq 7)) "exit $($r.Code) (want 7)"

    $r = Invoke-Hull @('exec', '--env', 'FOO=bar', '--cwd', '/tmp', 'hullwin-e2e-a', '--', '/bin/sh', '-c', 'echo FOO=$FOO pwd=$(pwd)')
    $ok = ($r.Code -eq 0) -and ($r.Out -match 'FOO=bar pwd=/tmp')
    Step 'S09' 'exec: --env and --cwd reach the guest' $ok "exit $($r.Code)"

    $piped = 'piped-line' | & $Hull --store-dir $Store exec hullwin-e2e-a -- cat 2>&1 | ForEach-Object { "$_" }
    $pc = $LASTEXITCODE
    Write-Host "--- piped stdin into hull exec -- cat"
    foreach ($line in $piped) { Write-Host "    $line" }
    Step 'S10' 'exec: piped stdin reaches the guest' (($pc -eq 0) -and (@($piped) -join "`n") -match 'piped-line') "exit $pc"

    $gw = Start-Process -FilePath $Hull -ArgumentList @('--store-dir', $Store, 'network-gateway', '--socket', $GwSock, '--api', $GwApi) `
        -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $Work 'gw.out') -RedirectStandardError (Join-Path $Work 'gw.err')
    $null = $gw.Handle
    Add-Record 'hull' $gw.Id 'gateway'
    $up = $false
    for ($i = 0; $i -lt 60 -and -not $up; $i++) {
        if (Test-Path -LiteralPath "$GwSock.qemu") { $up = $true } else { Start-Sleep -Milliseconds 500 }
    }
    Step 'S11' 'network-gateway: serves the join socket' $up "gateway pid $($gw.Id)"

    $acl = $null
    if (Test-Path -LiteralPath $RunDir) { $acl = Get-Acl -LiteralPath $RunDir }
    $wide = @()
    if ($acl) {
        $wide = @($acl.Access | Where-Object { $_.IdentityReference.Value -match '^(Everyone|BUILTIN\\Users|NT AUTHORITY\\Authenticated Users)$' })
    }
    Step 'S12' 'network-gateway: the gateway socket directory grants no Everyone, Users or Authenticated Users' (($acl -ne $null) -and ($wide.Count -eq 0)) "entries: $(if ($acl) { @($acl.Access).Count } else { 'no directory' })"

    # The fetch prints a count, not the page, and the command has no quotes:
    # the guest shell did not parse a command with quoted arguments inside
    # a command substitution.
    $cmdG = 'ip addr show eth0 | grep 10.87.0.10; wget -T 20 -qO- http://example.com | grep -c Example | sed s/^/NET-RESULT=/; echo NET-DONE; sleep 3'
    $r = Invoke-Hull @('run', '-d', '--mem', '256', '--name', 'hullwin-e2e-g', '--net', 'shared', '--gateway-sock', $GwSock, '--gateway-cidr', '10.87.0.10/24', '--wait-ip', $Image, '--', '/bin/sh', '-c', $cmdG)
    $ok = ($r.Code -eq 0)
    if ($ok) {
        Add-Record 'hvi' (Get-InstancePid 'hullwin-e2e-g') 'hullwin-e2e-g'
        $ok = Wait-Log 'hullwin-e2e-g' 'NET-DONE' 240
    }
    $log = (Get-HullQuiet @('logs', 'hullwin-e2e-g')).Out
    Write-Host "--- guest log of hullwin-e2e-g (outbound network)"
    foreach ($line in ($log -split "`n")) { Write-Host "    $line" }
    $ok = $ok -and ($log -match '10\.87\.0\.10') -and ($log -match 'NET-RESULT=1')
    Step 'S13' 'gateway: the guest keeps its address and reaches the outside network' $ok "exit $($r.Code)"


    Write-Host "=== Start phase: $script:steps steps, $script:fails failed"
}

function Finish-Phase {
    Write-Host "=== Finish phase"
    New-Item -ItemType Directory -Force -Path $WsDir | Out-Null
    [IO.File]::WriteAllText((Join-Path $WsDir 'hello.txt'), "hello-from-host`n")
    Remove-Item -LiteralPath (Join-Path $WsDir 'guest.txt') -ErrorAction SilentlyContinue
    $cmdS = 'cat /work/hello.txt; echo from-guest > /work/guest.txt; echo SHARE-DONE; sleep 3'
    $r = Invoke-Hull @('run', '-d', '--mem', '256', '--name', 'hullwin-e2e-s', '--shared-dir', ($WsDir + ':/work'), $Image, '--', '/bin/sh', '-c', $cmdS)
    $ok = ($r.Code -eq 0)
    if ($ok) {
        Add-Record 'hvi' (Get-InstancePid 'hullwin-e2e-s') 'hullwin-e2e-s'
        $ok = Wait-Log 'hullwin-e2e-s' 'SHARE-DONE' 240
    }
    $guestFile = Join-Path $WsDir 'guest.txt'
    $fromGuest = ''
    if (Test-Path -LiteralPath $guestFile) { $fromGuest = (Get-Content -LiteralPath $guestFile -Raw).Trim() }
    $log = (Get-HullQuiet @('logs', 'hullwin-e2e-s')).Out
    $ok = $ok -and ($log -match 'hello-from-host') -and ($fromGuest -eq 'from-guest')
    Step 'S14' 'workspace share: the guest reads the host file and its write reaches the host' $ok "host reads guest.txt as [$fromGuest], exit $($r.Code)"

    $r = Invoke-Hull @('ps')
    $ok = ($r.Code -eq 0) -and ($r.Out -match 'hullwin-e2e-s') -and ($r.Out -match 'hullwin-e2e-a') -and ($r.Out -match 'hullwin-e2e-b')
    Step 'S15' 'ps lists the instances still running (a, b and the share instance)' $ok "exit $($r.Code)"

    $pidA = Get-InstancePid 'hullwin-e2e-a'
    $sw = [Diagnostics.Stopwatch]::StartNew()
    $r = Invoke-Hull @('stop', 'hullwin-e2e-a')
    $took = $sw.Elapsed.TotalSeconds
    $gone = Wait-Gone $pidA $Hvi 60
    $term = Get-HullQuiet @('logs', 'hullwin-e2e-a')
    $ok = ($r.Code -eq 0) -and $gone -and ($term.Out -match 'GOT-TERM') -and ($term.Out -match 'guest stopped: SystemOff')
    Step 'F01' 'stop: the guest agent stage ends the guest, the application traps TERM, hvi exits' $ok ("exit $($r.Code) after {0:n1}s" -f $took)

    $r = Invoke-Hull @('rm', 'hullwin-e2e-a')
    Step 'F02' 'rm of the stopped instance' ($r.Code -eq 0) "exit $($r.Code)"

    $pidB = Get-InstancePid 'hullwin-e2e-b'
    $r = Invoke-Hull @('stop', '--timeout', '30', 'hullwin-e2e-b')
    $gone = Wait-Gone $pidB $Hvi 60
    Step 'F03' 'stop with --timeout 30 of an instance that ignores TERM ends its hvi' (($r.Code -eq 0) -and $gone) "exit $($r.Code)"

    $r = Invoke-Hull @('rm', 'hullwin-e2e-b')
    Step 'F04' 'rm of the second instance' ($r.Code -eq 0) "exit $($r.Code)"

    $r = Invoke-Hull @('rmi', $Image)
    $ok = ($r.Code -ne 0) -and ($r.Out -match 'hullwin-e2e-[gs]')
    Step 'F05' 'rmi refuses an image with running instances and names them' $ok "exit $($r.Code)"

    # The network and share guests power off on their own after their
    # markers, so their instances are normally stopped already. A guest that
    # is still up is stopped first.
    # ps brings the recorded status of the instances that ended with their
    # guest up to date, and rm refuses an instance whose status still says
    # running.
    $null = Invoke-Hull @('ps', '-a')
    foreach ($n in 'hullwin-e2e-g', 'hullwin-e2e-s') {
        $pn = Get-InstancePid $n
        if (Test-Alive $pn $Hvi) {
            $r = Invoke-Hull @('stop', $n)
            $gone = Wait-Gone $pn $Hvi 60
            Step ('F-stop-' + $n) "stop $n" (($r.Code -eq 0) -and $gone) "exit $($r.Code)"
        } else {
            Write-Host "--- $n ended with its guest, so no stop is needed"
        }
        $r = Invoke-Hull @('rm', $n)
        Step ('F-rm-' + $n) "rm $n" ($r.Code -eq 0) "exit $($r.Code)"
    }

    $gwPid = Get-Recorded 'hull' 'gateway'
    if (Test-Alive $gwPid $Hull) { Stop-Process -Id $gwPid -Force -ErrorAction SilentlyContinue }
    $gone = Wait-Gone $gwPid $Hull 30
    Step 'F06' 'the network gateway ends' $gone "gateway pid $gwPid"

    $r = Invoke-Hull @('ps', '-a')
    $ok = ($r.Code -eq 0) -and ($r.Out -notmatch 'hullwin-e2e')
    Step 'F07' 'ps -a lists no e2e instance after rm' $ok "exit $($r.Code)"

    $r = Invoke-Hull @('rmi', $Image)
    Step 'F08' 'rmi of the image with no instances' ($r.Code -eq 0) "exit $($r.Code)"

    $left = 0
    foreach ($line in (Get-Content -LiteralPath $PidFile -ErrorAction SilentlyContinue)) {
        $f = $line.Split('|')
        if ($f.Count -lt 3) { continue }
        $expect = $Hvi
        if ($f[0] -eq 'hull') { $expect = $Hull }
        if (Test-Alive ([int]$f[1]) $expect) { $left++ }
    }
    Step 'F09' 'no process started by this run is left behind' ($left -eq 0) "$left recorded process(es) alive"

    Write-Host "=== Finish phase: $script:steps steps in all, $script:fails failed"
}

$exitCode = 0
try {
    if ($Phase -eq 'All' -or $Phase -eq 'Start') { Start-Phase }
    if ($Phase -eq 'All' -or $Phase -eq 'Finish') { Finish-Phase }
} catch {
    Write-Host "STEP EXC FAIL script error -- $($_.Exception.Message)"
    $script:fails++
} finally {
    if ($Phase -ne 'Start' -or $script:fails -gt 0) {
        Stop-Recorded
        if ($Phase -ne 'Start') { Remove-Item -LiteralPath $PidFile -ErrorAction SilentlyContinue }
    }
    Show-Remaining
}

Write-Host "E2E SUMMARY phase=$Phase steps=$script:steps failed=$script:fails"
exit $script:fails
