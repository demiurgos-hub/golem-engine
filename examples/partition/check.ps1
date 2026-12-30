# Verify both generated worlds against this checkout without changing go.work.
[CmdletBinding()]
param([switch]$Scale, [switch]$Race)

$ErrorActionPreference = 'Stop'
if ($Scale -and $Race) { throw 'Run timing and race checks separately.' }
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path
$work = Join-Path 'D:/Demiurgos/tests/physics-validation' ('partition-' + [guid]::NewGuid().ToString('N'))
$previousWork = $env:GOWORK
$previousScale = $env:GOLEM_PARTITION_SCALE
$previousToolchain = $env:GOTOOLCHAIN
$null = New-Item -ItemType Directory -Path $work
$exe = Join-Path $work 'golem-bake.exe'
Push-Location -LiteralPath $root
try {
    $env:GOTOOLCHAIN = 'go1.27.5'
    $env:GOWORK = Join-Path $work 'go.work'
    $modules = @('.', 'golem/collision', 'golem/collision/cp', 'golem/collision/resolv', 'golem/nav', 'golem/geometry',
        'golem/physics3d', 'golem/physics3d/box3d', 'examples/partition')
    $paths = $modules | ForEach-Object { '    "' + (Resolve-Path -LiteralPath $_).Path.Replace('\', '/') + '"' }
    @('go 1.27.5', 'use (') + $paths + ')' | Set-Content -LiteralPath $env:GOWORK -Encoding ascii
    go build -o $exe github.com/demiurgos-hub/golem-engine/cmd/golem-bake
    if ($LASTEXITCODE) { throw 'Could not build golem-bake.' }
    foreach ($world in 'world2d','world3d') {
        Push-Location -LiteralPath (Join-Path $PSScriptRoot $world)
        try {
            & $exe --check
            if ($LASTEXITCODE) { throw "Stale generated files in $world." }
        } finally { Pop-Location }
    }
    $walk = Join-Path $work 'walk.exe'
    go build -o $walk github.com/demiurgos-hub/golem-engine/examples/partition/cmd/walk
    if ($LASTEXITCODE) { throw 'Could not build the interactive demo.' }
    Write-Output "Play with & '$walk' -world 2d or -world 3d"
    $flags = @('-count=1','-v')
    if ($Race) { $flags += '-race' }
    $env:GOLEM_PARTITION_SCALE = if ($Scale) { '1' } else { '0' }
    go test @flags github.com/demiurgos-hub/golem-engine/examples/partition/... 2>&1 |
        Tee-Object -FilePath (Join-Path $work 'results.log')
    if ($LASTEXITCODE) { throw 'Partition tests failed.' }
} finally {
    $env:GOWORK = $previousWork
    $env:GOLEM_PARTITION_SCALE = $previousScale
    $env:GOTOOLCHAIN = $previousToolchain
    Pop-Location
    Write-Output "Evidence saved in $work"
}
