[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [ValidateSet('Sign', 'Verify')]
    [string]$Action,
    [Parameter(Mandatory = $true)]
    [string]$Path
)

$ErrorActionPreference = 'Stop'
try {
    $file = (Get-Item -LiteralPath $Path).FullName
    $thumbprint = $env:YUE_WINDOWS_CERT_THUMBPRINT
    if ($thumbprint -notmatch '^[0-9A-Fa-f]{40}$') {
        throw 'Set YUE_WINDOWS_CERT_THUMBPRINT to the signing certificate thumbprint.'
    }

    function Get-SignTool {
        $signtool = $env:YUE_SIGNTOOL
        if (-not $signtool) {
            $command = Get-Command signtool.exe -ErrorAction SilentlyContinue
            if ($command) {
                $signtool = $command.Source
            } else {
                $sdk = Join-Path ${env:ProgramFiles(x86)} 'Windows Kits\10\bin'
                $installed = Get-ChildItem -Path (Join-Path $sdk '*\x64\signtool.exe') -ErrorAction SilentlyContinue |
                    Where-Object { $_.Directory.Parent.Name -match '^\d+\.\d+\.\d+\.\d+$' } |
                    Sort-Object { [version]$_.Directory.Parent.Name } -Descending |
                    Select-Object -First 1
                if ($installed) { $signtool = $installed.FullName }
            }
        }
        if (-not $signtool) {
            throw 'Install Windows SDK SignTool or set YUE_SIGNTOOL to its executable path.'
        }
        return $signtool
    }

    if ($Action -eq 'Sign') {
        $signtool = Get-SignTool
        $timestamp = $null
        if (-not [uri]::TryCreate($env:YUE_WINDOWS_TIMESTAMP_URL, [UriKind]::Absolute, [ref]$timestamp) -or
            $timestamp.Scheme -ne 'https' -or $timestamp.UserInfo) {
            throw 'Set YUE_WINDOWS_TIMESTAMP_URL to the HTTPS RFC 3161 timestamp service.'
        }
        & $signtool sign /s My /sha1 $thumbprint /fd SHA256 /tr $timestamp.AbsoluteUri /td SHA256 $file
        if ($LASTEXITCODE -ne 0) { throw "SignTool sign failed for $([IO.Path]::GetFileName($file))." }
    }

    $signature = Get-AuthenticodeSignature -LiteralPath $file
    if ($signature.Status -ne 'Valid' -or
        -not $signature.SignerCertificate -or
        $signature.SignerCertificate.Thumbprint -ne $thumbprint -or
        -not $signature.TimeStamperCertificate) {
        throw "Authenticode verification failed for $([IO.Path]::GetFileName($file)) ($($signature.Status)). Expected trusted publisher and timestamp."
    }
    if (-not $signtool) { $signtool = Get-SignTool }
    & $signtool verify /pa /all /tw $file
    if ($LASTEXITCODE -ne 0) { throw "SignTool verify failed for $([IO.Path]::GetFileName($file))." }
    exit 0
} catch {
    [Console]::Error.WriteLine($_.Exception.Message)
    exit 1
}
