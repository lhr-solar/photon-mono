$ErrorActionPreference = "Stop"
$Root = Resolve-Path (Join-Path $PSScriptRoot "..\..")
# The web-release preset's binaryDir (CMakePresets.json).
$Web = Join-Path $Root "..\out\build\web-release"
$Port = 8080
if ($args.Count -ge 1) { $Port = [int]$args[0] }

if (-not (Test-Path (Join-Path $Web "photon.html"))) {
    throw "photon.html not found in $Web. Run: photon build client --ui web"
}

Write-Host "Serving $Web on http://127.0.0.1:$Port/photon.html"
Write-Host "The page connects to photon-server's /v2 socket on 127.0.0.1:6900. Start it separately, for example:"
Write-Host "  photon server      (from the repo root)"
python -m http.server $Port --directory $Web
