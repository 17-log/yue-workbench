param(
    [Parameter(Mandatory)][string] $Agent,
    [Parameter(Mandatory)][string] $Setup,
    [Parameter(Mandatory)][string] $FixtureRoot,
    [switch] $Worker
)

$ErrorActionPreference = 'Stop'
$resultPath = Join-Path $FixtureRoot 'system-result.json'

if ($Worker) {
    try {
        if (-not [Security.Principal.WindowsIdentity]::GetCurrent().IsSystem) {
            throw 'The scheduled acceptance check must run as SYSTEM.'
        }
        $state = Join-Path $FixtureRoot 'isolated-state'
        $destination = Join-Path $FixtureRoot 'isolated-install'
        $registry = 'HKCU:\Software\YUE Workbench'
        $startedWithRegistryKey = Test-Path $registry

        function Invoke-AcceptanceProcess([string] $File, [string] $Arguments) {
            $start = [Diagnostics.ProcessStartInfo]::new($File, $Arguments)
            $start.UseShellExecute = $false
            $start.RedirectStandardOutput = $true
            $start.RedirectStandardError = $true
            $start.StandardOutputEncoding = [Text.Encoding]::UTF8
            $start.StandardErrorEncoding = [Text.Encoding]::UTF8
            $process = [Diagnostics.Process]::Start($start)
            try {
                $output = $process.StandardOutput.ReadToEndAsync()
                $errorOutput = $process.StandardError.ReadToEndAsync()
                $process.WaitForExit()
                return @{ ExitCode = $process.ExitCode; Output = $output.Result; Errors = $errorOutput.Result }
            } finally {
                $process.Dispose()
            }
        }

        $probe = Invoke-AcceptanceProcess $Agent "-state-dir `"$state`" probe"
        $report = $probe.Output | ConvertFrom-Json
        $bind = Invoke-AcceptanceProcess $Agent "-state-dir `"$state`" bind"
        $install = Invoke-AcceptanceProcess $Setup "/S /D=$destination"
        $result = @{
            Account = $report.Account
            Result = $report.Result
            Code = $report.Code
            Build = $report.Build
            NativeArch = $report.NativeArch
            StateLocation = $report.StateLocation
            ReportedRuntime = $report.RuntimeState
            ProbeExit = $probe.ExitCode
            BindExit = $bind.ExitCode
            BindDenied = $bind.Errors.Contains('OS_USER_UNSUPPORTED')
            SetupExit = $install.ExitCode
            NoStateWrites = -not (Test-Path -LiteralPath $state)
            NoInstallWrites = -not (Test-Path -LiteralPath $destination)
            RegistryUnchanged = (Test-Path $registry) -eq $startedWithRegistryKey
        }
    } catch {
        $result = @{ Error = $_.Exception.Message; Trace = $_.ScriptStackTrace }
    }
    $temp = Join-Path $FixtureRoot 'system-result.tmp'
    $result | ConvertTo-Json | Set-Content -LiteralPath $temp -Encoding UTF8
    Move-Item -LiteralPath $temp -Destination $resultPath
    exit
}

$name = 'YUE-PrecheckAcceptance-' + [Guid]::NewGuid().ToString('N')
$principal = New-ScheduledTaskPrincipal -UserId 'S-1-5-18' -LogonType ServiceAccount -RunLevel Highest
$source = Get-Content -LiteralPath $PSCommandPath -Raw
# Encode the on-demand command for Task Scheduler's Unicode argument field.
$command = "& { $source } -Agent '$($Agent.Replace("'", "''"))' -Setup '$($Setup.Replace("'", "''"))' -FixtureRoot '$($FixtureRoot.Replace("'", "''"))' -Worker"
$encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($command))
$arguments = "-NoProfile -NonInteractive -EncodedCommand $encoded"
$action = New-ScheduledTaskAction -Execute (Join-Path $PSHOME 'powershell.exe') -Argument $arguments
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Minutes 2) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
$registered = $false
try {
    Register-ScheduledTask -TaskName $name -Action $action -Principal $principal -Settings $settings | Out-Null
    $registered = $true
    Start-ScheduledTask -TaskName $name
    $deadline = (Get-Date).AddSeconds(45)
    while (-not (Test-Path -LiteralPath $resultPath)) {
        if ((Get-Date) -ge $deadline) {
            throw "SYSTEM acceptance worker timed out. Task result $((Get-ScheduledTaskInfo -TaskName $name).LastTaskResult)"
        }
        Start-Sleep -Milliseconds 150
    }
    Get-Content -LiteralPath $resultPath -Raw -Encoding UTF8
} finally {
    if ($registered) {
        Stop-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
        Unregister-ScheduledTask -TaskName $name -Confirm:$false
    }
}
