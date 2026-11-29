[CmdletBinding()]
param(
    [string]$Version,
    [string]$Output,
    [string]$GOOS = $env:GOOS,
    [string]$GOARCH = $env:GOARCH,
    [ValidateSet("auto", "on", "off")]
    [string]$CGO = "auto",
    [switch]$Race,
    [switch]$Rebuild
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$Root = Split-Path -Parent $PSScriptRoot

function Invoke-GitText {
    param([string[]]$Arguments)
    try {
        return (& git -C $Root @Arguments 2>$null | Select-Object -First 1).Trim()
    } catch {
        return ""
    }
}

function Resolve-Version {
    if (-not [string]::IsNullOrWhiteSpace($Version)) {
        return $Version.TrimStart("v")
    }
    if (-not [string]::IsNullOrWhiteSpace($env:CODEX_GO_VERSION)) {
        return $env:CODEX_GO_VERSION.TrimStart("v")
    }
    $VersionFile = Join-Path $Root "VERSION"
    if (Test-Path -LiteralPath $VersionFile) {
        $FileVersion = ([System.IO.File]::ReadAllText($VersionFile)).Trim().TrimStart("v")
        if ($FileVersion) { return $FileVersion }
    }
    $tag = Invoke-GitText -Arguments @("describe", "--tags", "--exact-match", "HEAD")
    if ($tag) {
        return $tag -replace "^(?:go-)?v", ""
    }
    $commit = Invoke-GitText -Arguments @("rev-parse", "--short=12", "HEAD")
    if ($commit) {
        return "0.0.0-dev+$commit"
    }
    return "0.0.0-dev"
}

$HostGOOS = (& go env GOOS).Trim()
$HostGOARCH = (& go env GOARCH).Trim()
if (-not $GOOS) { $GOOS = $HostGOOS }
if (-not $GOARCH) { $GOARCH = $HostGOARCH }
$ResolvedVersion = Resolve-Version
$Extension = if ($GOOS -eq "windows") { ".exe" } else { "" }
if ([string]::IsNullOrWhiteSpace($Output)) {
    $Output = Join-Path $Root "bin/codex$Extension"
} elseif (-not [System.IO.Path]::IsPathRooted($Output)) {
    $Output = Join-Path $Root $Output
}

$Output = [System.IO.Path]::GetFullPath($Output)
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $Output) | Out-Null

$env:GOOS = $GOOS
$env:GOARCH = $GOARCH
switch ($CGO) {
    "on" { $env:CGO_ENABLED = "1" }
    "off" { $env:CGO_ENABLED = "0" }
    default {
        if ($GOOS -ne $HostGOOS -or $GOARCH -ne $HostGOARCH) {
            $env:CGO_ENABLED = "0"
        }
    }
}

# Linux packages pin the digest of the bundled bubblewrap they carry, so the
# sandbox refuses to run a replaced launcher (Rust build.rs stamps
# CODEX_BWRAP_SHA256 the same way).
$BwrapDigestFlag = ""
if ($GOOS -eq "linux") {
    $BwrapDigestFile = Join-Path $Root "third_party/bwrap/build/$GOOS-$GOARCH/bundled-bwrap.sha256"
    if (Test-Path -LiteralPath $BwrapDigestFile) {
        $BwrapSha = ([System.IO.File]::ReadAllText($BwrapDigestFile)).Trim()
        if ($BwrapSha) { $BwrapDigestFlag = "-X codex_go/sandbox/linuxsandbox.bundledBwrapSHA256=$BwrapSha" }
    }
}
$StatsigClientKeyFlag = ""
$StatsigClientKey = $env:CODEX_BUNDLED_STATSIG_CLIENT_KEY
if (-not [string]::IsNullOrWhiteSpace($StatsigClientKey)) {
    $StatsigClientKeyFlag = "-X codex_go/statsig.BundledClientKey=$($StatsigClientKey.Trim())"
}
$ldflags = "-s -w -X codex_go/doctor.buildVersion=$ResolvedVersion -X codex_go/appserver.buildVersion=$ResolvedVersion -X codex_go/mcp.buildVersion=$ResolvedVersion $StatsigClientKeyFlag $BwrapDigestFlag"
$arguments = @("build", "-trimpath", "-buildvcs=false", "-ldflags", $ldflags, "-o", $Output)
if ($Race) { $arguments += "-race" }
if ($Rebuild) { $arguments += "-a" }
$arguments += "./cmd/codex"

Write-Host "==> Building Codex Go $ResolvedVersion for $GOOS/$GOARCH"
& go @arguments
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "==> Built $Output"
if ($GOOS -eq "windows") {
    $ResourcesDir = Join-Path (Split-Path -Parent $Output) "codex-resources"
    New-Item -ItemType Directory -Force -Path $ResourcesDir | Out-Null
    $WindowsHelpers = @(
        @{ Name = "codex-command-runner.exe"; Package = "./cmd/codex-command-runner" },
        @{ Name = "codex-windows-sandbox-setup.exe"; Package = "./cmd/codex-windows-sandbox-setup" },
        @{ Name = "codex-windows-sandbox-service.exe"; Package = "./cmd/codex-windows-sandbox-service" }
    )
    foreach ($Helper in $WindowsHelpers) {
        $HelperOutput = Join-Path $ResourcesDir $Helper.Name
        $HelperArguments = @("build", "-trimpath", "-buildvcs=false", "-ldflags", $ldflags, "-o", $HelperOutput)
        if ($Race) { $HelperArguments += "-race" }
        if ($Rebuild) { $HelperArguments += "-a" }
        $HelperArguments += $Helper.Package
        & go @HelperArguments
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        Write-Host "==> Built $HelperOutput"
    }
}
$HostOutput = Join-Path (Split-Path -Parent $Output) "codex-code-mode-host$Extension"
$hostArguments = @("build", "-trimpath", "-buildvcs=false", "-ldflags", $ldflags, "-o", $HostOutput)
if ($Race) { $hostArguments += "-race" }
if ($Rebuild) { $hostArguments += "-a" }
$hostArguments += "./cmd/codex-code-mode-host"
& go @hostArguments
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host "==> Built $HostOutput"

# The standalone executor ships beside the CLI (Rust #57837).
$ExecServerOutput = Join-Path (Split-Path -Parent $Output) "codex-exec-server$Extension"
$execServerArguments = @("build", "-trimpath", "-buildvcs=false", "-ldflags", $ldflags, "-o", $ExecServerOutput)
if ($Race) { $execServerArguments += "-race" }
if ($Rebuild) { $execServerArguments += "-a" }
$execServerArguments += "./cmd/codex-exec-server"
& go @execServerArguments
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host "==> Built $ExecServerOutput"

# The voice helper ships inside the package's private voice runtime. It is
# stamped with the same identity as the CLI so the same-build handshake holds.
$VoiceBinDir = Join-Path (Split-Path -Parent $Output) "codex-resources/voice/bin"
New-Item -ItemType Directory -Force -Path $VoiceBinDir | Out-Null
$VoiceOutput = Join-Path $VoiceBinDir "codex-voice-host$Extension"
$voiceLdflags = "-s -w -X main.buildCommit=$ResolvedVersion"
$voiceArguments = @("build", "-trimpath", "-buildvcs=false", "-ldflags", $voiceLdflags, "-o", $VoiceOutput)
if ($Race) { $voiceArguments += "-race" }
if ($Rebuild) { $voiceArguments += "-a" }
$voiceArguments += "./cmd/codex-voice-host"
& go @voiceArguments
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Host "==> Built $VoiceOutput"

# The packaged codec ships beside the helper. It is prepared per platform by
# third_party/voice/prepare_opus.py; a build without it produces a helper that
# runs the control plane but carries no audio.
$VoiceLibraryNames = @{
    "windows" = "libopus.dll"
    "darwin"  = "libopus.0.dylib"
    "linux"   = "libopus.so.0"
}
$VoiceLibraryName = $VoiceLibraryNames[$GOOS]
$PreparedCodec = Join-Path $Root "third_party/voice/build/$GOOS-$GOARCH/lib/$VoiceLibraryName"
if (Test-Path -LiteralPath $PreparedCodec) {
    $VoiceLibDir = Join-Path (Split-Path -Parent $Output) "codex-resources/voice/lib"
    New-Item -ItemType Directory -Force -Path $VoiceLibDir | Out-Null
    Copy-Item -LiteralPath $PreparedCodec -Destination (Join-Path $VoiceLibDir $VoiceLibraryName) -Force
    Write-Host "==> Staged voice codec $VoiceLibraryName"
} else {
    Write-Warning "voice codec for $GOOS/$GOARCH is not prepared; run third_party/voice/prepare_opus.py --platform $GOOS-$GOARCH"
}
if ($GOOS -eq $HostGOOS -and $GOARCH -eq $HostGOARCH) {
    & $Output --version
}

# A managed daemon seeds itself from a complete CLI package, so the build marks
# the tree it just produced with the manifest that names the entrypoint and the
# packaged resources (Rust codex-package.json). The executable sits at the
# package root, which is the layout install.PackageLayoutFromExe resolves for a
# locally built CLI.
$OutputDir = Split-Path -Parent $Output
if ((Split-Path -Leaf $OutputDir) -eq "bin") {
    $Triples = @{
        "windows/amd64" = "x86_64-pc-windows-msvc"
        "windows/arm64" = "aarch64-pc-windows-msvc"
        "darwin/amd64"  = "x86_64-apple-darwin"
        "darwin/arm64"  = "aarch64-apple-darwin"
        "linux/amd64"   = "x86_64-unknown-linux-musl"
        "linux/arm64"   = "aarch64-unknown-linux-musl"
    }
    $Triple = $Triples["$GOOS/$GOARCH"]
    if (-not $Triple) { $Triple = "$GOOS/$GOARCH" }
    $ManifestPath = Join-Path $OutputDir "codex-package.json"
    $Manifest = [ordered]@{
        layoutVersion = 1
        version       = $ResolvedVersion
        target        = $Triple
        variant       = "codex"
        entrypoint    = "codex$Extension"
        execServer    = "codex-exec-server$Extension"
        resourcesDir  = "codex-resources"
        pathDir       = "codex-path"
    }
    [System.IO.File]::WriteAllText($ManifestPath, ($Manifest | ConvertTo-Json), [System.Text.UTF8Encoding]::new($false))
    Write-Host "==> Wrote $ManifestPath"

    # The packaged CLI resolves its own search backend from the package's
    # codex-path directory (Rust `package_layout.path_dir`), so every package
    # carries the pinned ripgrep binary; a package without it cannot be
    # installed as a managed daemon.
    $RipgrepName = "rg$Extension"
    $PreparedRipgrep = Join-Path $Root "third_party/ripgrep/build/$GOOS-$GOARCH/bin/$RipgrepName"
    if (Test-Path -LiteralPath $PreparedRipgrep) {
        $PathDir = Join-Path $OutputDir "codex-path"
        New-Item -ItemType Directory -Force -Path $PathDir | Out-Null
        Copy-Item -LiteralPath $PreparedRipgrep -Destination (Join-Path $PathDir $RipgrepName) -Force
        Write-Host "==> Staged $RipgrepName"
    } else {
        Write-Warning "ripgrep for $GOOS/$GOARCH is not prepared; run third_party/ripgrep/prepare_ripgrep.py --platform $GOOS-$GOARCH"
    }

    # Linux packages carry the sandbox launcher the CLI runs when no system bwrap
    # is on PATH (Rust codex-resources/bwrap). A Windows host stages the pinned
    # upstream binary with --prebuilt instead of compiling bubblewrap.
    if ($GOOS -eq "linux") {
        $PreparedBwrap = Join-Path $Root "third_party/bwrap/build/$GOOS-$GOARCH/bin/bwrap"
        if (Test-Path -LiteralPath $PreparedBwrap) {
            $ResourcesDir = Join-Path $OutputDir "codex-resources"
            New-Item -ItemType Directory -Force -Path $ResourcesDir | Out-Null
            Copy-Item -LiteralPath $PreparedBwrap -Destination (Join-Path $ResourcesDir "bwrap") -Force
            Write-Host "==> Staged bwrap"
        } else {
            Write-Warning "bubblewrap for $GOOS/$GOARCH is not prepared; run third_party/bwrap/prepare_bwrap.py --platform $GOOS-$GOARCH --prebuilt"
        }
    }
}
