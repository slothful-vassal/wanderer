param(
    [Parameter(Mandatory)]
    [ValidateSet('NativeGo', 'Packages', 'Worker', 'Dev')]
    [string]$Phase
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_OS -ne 'Windows') {
    throw 'This probe only runs on the Windows GitHub Actions runner'
}

function Invoke-Checked([string]$Program) {
    & $Program @args
    if ($LASTEXITCODE -ne 0) {
        throw "$(Split-Path -Leaf $Program) failed (exit $LASTEXITCODE)"
    }
}

function Get-VerifiedAsset([string]$Url, [string]$Destination, [string]$Sha256) {
    Invoke-WebRequest -Uri $Url -OutFile $Destination -TimeoutSec 120
    if ((Get-FileHash -LiteralPath $Destination -Algorithm SHA256).Hash -ine $Sha256) {
        throw "SHA256 mismatch: $(Split-Path -Leaf $Destination)"
    }
    Write-Host "Verified SHA256: $(Split-Path -Leaf $Destination) $Sha256"
}

function Assert-PackageSearchPaths([string]$Pkgconf, [string]$Option, [string]$Flag, [string]$Root) {
    $flags = (Invoke-Checked $Pkgconf $Option vips) -join ' '
    foreach ($arg in ($flags.Trim() -split '\s+')) {
        if (!$arg.StartsWith($Flag, [StringComparison]::Ordinal) -or
            ![IO.Path]::GetFullPath($arg.Substring(2)).StartsWith("$Root\", [StringComparison]::OrdinalIgnoreCase)) {
            throw "Unexpected path in pkgconf $Option"
        }
    }
}

function Assert-VipsRelocation([string]$Pkgconf, [string]$Root) {
    foreach ($module in 'vips', 'glib-2.0', 'gio-2.0', 'gobject-2.0') {
        $prefix = Invoke-Checked $Pkgconf --variable=prefix $module
        if (!$prefix -or [IO.Path]::GetFullPath($prefix) -ine $Root) {
            throw "pkgconf did not relocate $module into the verified package"
        }
    }
    Assert-PackageSearchPaths $Pkgconf '--cflags-only-I' '-I' $Root
    Assert-PackageSearchPaths $Pkgconf '--libs-only-L' '-L' $Root
}

function Get-PatchedGlibPc([string]$Text) {
    $fields = [regex]::Matches($Text, '(?m)^Libs:[^\r\n]*')
    if ($fields.Count -ne 1 -or
        $fields[0].Value -cnotmatch '^Libs:[ \t]+-L\$\{libdir\}[ \t]+-lglib-2\.0[ \t]+-lintl[ \t]*$') {
        throw 'Unexpected public Libs field in pinned glib-2.0.pc'
    }
    $field = $fields[0]
    $intl = [regex]::Match($field.Value, '[ \t]+-lintl(?=[ \t]*$)')
    return $Text.Remove($field.Index + $intl.Index, $intl.Length)
}

function Test-StartupModules([string]$Worker, [string]$DllDir, [string]$Scratch) {
    # Same minimal environment as photo-platform.go on Windows. Keep stdin
    # open so the Worker waits before vips_init; this is a loader snapshot,
    # not a trace of later codec/plugin loads during the image cases.
    $start = [Diagnostics.ProcessStartInfo]::new($Worker)
    $start.UseShellExecute = $false
    $start.WorkingDirectory = $Scratch
    $start.RedirectStandardInput = $true
    $start.RedirectStandardOutput = $true
    $start.RedirectStandardError = $true
    $start.Environment.Clear()
    $start.Environment['SystemRoot'] = $env:SystemRoot
    $start.Environment['LC_ALL'] = 'C'
    $start.Environment['PATH'] = $DllDir
    foreach ($name in 'HOME', 'TMPDIR', 'TEMP', 'TMP') {
        $start.Environment[$name] = $Scratch
    }

    $clock = [Diagnostics.Stopwatch]::StartNew()
    $child = [Diagnostics.Process]::Start($start)
    try {
        do {
            Start-Sleep -Milliseconds 200
            $child.Refresh()
            if ($child.HasExited) {
                throw "Worker exited before DLL inspection (exit $($child.ExitCode))"
            }
            $modules = @($child.Modules | ForEach-Object FileName)
        } until ($modules -contains (Join-Path $DllDir 'libvips-42.dll') -or $clock.Elapsed.TotalSeconds -ge 15)

        if ($modules -notcontains (Join-Path $DllDir 'libvips-42.dll')) {
            throw 'Worker did not load the verified libvips-42.dll at startup'
        }
        $bundled = @()
        foreach ($module in $modules) {
            if ($module -ieq $Worker) { continue }
            $parent = Split-Path -Parent $module
            $name = Split-Path -Leaf $module
            if ($name -match '^(msys|cygwin)' -or [IO.Path]::GetExtension($name) -ine '.dll') {
                throw "Unexpected Worker module: $name"
            }
            if ($parent -ieq $DllDir) {
                $bundled += $name
            } elseif ($parent -ine $system) {
                throw "Worker DLL outside verified package and System32: $name"
            }
        }
        Write-Host "PASS Worker startup DLL provenance (before vips_init): $($bundled -join ', ')"
    } finally {
        try {
            if (!$child.HasExited) {
                $child.Kill()
                if (!$child.WaitForExit(2000)) { throw 'Worker startup probe did not stop' }
            }
        } finally {
            $child.Dispose()
        }
    }
}

$system = Join-Path $env:SystemRoot 'System32'
$go = (Get-Command go.exe -CommandType Application).Source
$goCache = (Join-Path $env:RUNNER_TOOL_CACHE 'go') + '\'
if (!$go.StartsWith($goCache, [StringComparison]::OrdinalIgnoreCase)) {
    throw 'Expected the native Go executable from actions/setup-go'
}
$env:Path = $system

switch ($Phase) {
    'NativeGo' {
        if ($env:NATIVE_TARGET -ne 'windows/amd64' -or
            [Runtime.InteropServices.RuntimeInformation]::OSArchitecture -ne 'X64' -or
            [Runtime.InteropServices.RuntimeInformation]::ProcessArchitecture -ne 'X64' -or
            ((Invoke-Checked $go env GOHOSTOS GOHOSTARCH) -join '/') -ne $env:NATIVE_TARGET -or
            ((Invoke-Checked $go env GOOS GOARCH) -join '/') -ne $env:NATIVE_TARGET) {
            throw 'Wrong Windows runner, shell or Go architecture'
        }
        Invoke-Checked $go version
    }
    'Dev' {
        $git = 'C:\Program Files\Git\cmd\git.exe'
        if ((Invoke-Checked $git rev-parse "${env:DEV_REF}^{commit}") -cne $env:DEV_REF) {
            throw 'Wrong Dev commit'
        }
        Invoke-Checked $git merge-base --is-ancestor $env:DEV_REF HEAD
        Write-Host "Dev commit: $env:DEV_REF"
        $dev = New-Item -ItemType Directory -Path (Join-Path $env:RUNNER_TEMP "photo-dev-$([guid]::NewGuid())")
        $archive = Join-Path $dev.FullName 'dev.tar'
        Invoke-Checked $git archive --output $archive $env:DEV_REF db
        Invoke-Checked (Join-Path $system 'tar.exe') -xf $archive -C $dev.FullName
        Set-Location (Join-Path $dev.FullName 'db')
        if (Test-Path -LiteralPath photo-worker) { throw 'Unexpected Worker in Dev archive' }
        Invoke-Checked $go mod download
        $env:GOPROXY = 'off'
        Invoke-Checked $go mod verify
        Invoke-Checked $go build -buildvcs=false -trimpath -o (Join-Path $dev.FullName 'pocketbase.exe') .
    }
    default {
        $gccBin = 'C:\mingw64\bin'
        $gcc = Join-Path $gccBin 'gcc.exe'
        $env:Path = "$gccBin;$system"

        if ($Phase -eq 'Packages') {
            if ((Invoke-Checked $gcc -dumpmachine) -cne 'x86_64-w64-mingw32') {
                throw 'Expected the runner MinGW64 GCC'
            }
            $gccVersion = Invoke-Checked $gcc --version
            Write-Host $gccVersion[0]
            $work = (New-Item -ItemType Directory -Path (Join-Path $env:RUNNER_TEMP "photo-worker-$([guid]::NewGuid())")).FullName
            $zipName = 'vips-dev-x64-web-8.19.0.zip'
            $msiName = 'pkgconf-x64-3.0.11.msi'
            $zip = Join-Path $work $zipName
            $msi = Join-Path $work $msiName
            Get-VerifiedAsset "https://github.com/libvips/build-win64-mxe/releases/download/v8.19.0/$zipName" $zip `
                'daf0c7323d890263dddc20bbaa769bd42d01a7c499b146accb805ae2727f69f5'
            Get-VerifiedAsset "https://github.com/pkgconf/pkgconf/releases/download/pkgconf-3.0.11/$msiName" $msi `
                'ea99c87ab4a3dd8799d47ef196f66ca57d274ec4f49b25d2f48b7c9d9df0eb96'
            Expand-Archive -LiteralPath $zip -DestinationPath $work
            $msiDir = Join-Path $work 'pkgconf'
            # Windows Installer administrative extraction, not product installation.
            $extract = Start-Process -FilePath (Join-Path $system 'msiexec.exe') -Wait -PassThru `
                -ArgumentList "/a `"$msi`" /qn /norestart TARGETDIR=`"$msiDir`""
            if ($extract.ExitCode -ne 0) { throw "pkgconf extraction failed (exit $($extract.ExitCode))" }
        } else {
            $work = $env:PHOTO_WINDOWS_WORK
        }

        $vips = Join-Path $work 'vips-dev-8.19'
        if ($vips -match '\s') { throw 'Expected libvips scratch path without whitespace' }
        $dllDir = Join-Path $vips 'bin'
        $lib = Join-Path $vips 'lib'
        $imports = Join-Path $work 'imports'
        $pkg = @(Get-ChildItem -LiteralPath (Join-Path $work 'pkgconf') -Recurse -File -Filter pkgconf.exe)
        if ($pkg.Count -ne 1) { throw 'Expected exactly one extracted pkgconf.exe' }
        foreach ($path in 'include/vips/vips.h', 'lib/pkgconfig/vips.pc', 'lib/libvips.lib', 'bin/libvips-42.dll') {
            if (!(Test-Path -LiteralPath (Join-Path $vips $path) -PathType Leaf)) {
                throw "Missing expected libvips package file: $path"
            }
        }
        # No ambient package registry or include/library overrides. pkgconf
        # relocates the .pc prefix from its installed lib/pkgconfig location.
        foreach ($key in @((Get-ChildItem Env:PKG_CONFIG*).Name) + @(
            'CPATH', 'C_INCLUDE_PATH', 'CPLUS_INCLUDE_PATH', 'LIBRARY_PATH', 'COMPILER_PATH',
            'GCC_EXEC_PREFIX', 'CGO_CFLAGS', 'CGO_CPPFLAGS', 'CGO_CXXFLAGS', 'CGO_LDFLAGS'
        )) {
            if ($key) { Remove-Item "Env:$key" -ErrorAction SilentlyContinue }
        }
        $env:PKG_CONFIG_LIBDIR = (Join-Path $lib 'pkgconfig').Replace('\', '/')
        $env:PKG_CONFIG_RELOCATE_PATHS = '1'
        $env:Path = "$gccBin;$($pkg[0].DirectoryName);$system"
        $env:PKG_CONFIG = 'pkgconf.exe'
        $env:CC = $gcc
        $pc = $pkg[0].FullName
        $glibPc = Join-Path $lib 'pkgconfig/glib-2.0.pc'
        $originalGlibPc = Join-Path $work 'glib-2.0.pc.original'
        # A byte-preserving text mapping also keeps the original line endings.
        $pcEncoding = [Text.Encoding]::Latin1

        if ($Phase -eq 'Packages') {
            if ((Invoke-Checked $pc --version) -ne '3.0.11') { throw 'Unexpected pkgconf version' }
            Invoke-Checked $pc --atleast-version=8.16 vips
            if ((Invoke-Checked $pc --modversion vips) -ne '8.19.0') { throw 'Unexpected libvips version' }
            Assert-VipsRelocation $pc $vips
            Write-Host 'PASS native pkgconf 3.0.11 and libvips WEB 8.19.0 package layout and relocation'

            # Match cgo's dynamic queries. Keep a separate original and edit
            # only the freshly extracted working .pc, in place for relocation.
            $cflags = (Invoke-Checked $pc --cflags '--' vips) -join ' '
            $libs = ((Invoke-Checked $pc --libs '--' vips) -join ' ').Trim()
            $intl = [regex]::Matches($libs, '[ \t]*(?<!\S)-lintl(?!\S)')
            if ($intl.Count -ne 1) {
                throw 'Expected exactly one -lintl in the original dynamic vips link flags'
            }
            $expectedLibs = $libs.Remove($intl[0].Index, $intl[0].Length).Trim()
            Copy-Item -LiteralPath $glibPc -Destination $originalGlibPc
            $patched = Get-PatchedGlibPc ($pcEncoding.GetString([IO.File]::ReadAllBytes($originalGlibPc)))
            [IO.File]::WriteAllBytes($glibPc, $pcEncoding.GetBytes($patched))

            Assert-VipsRelocation $pc $vips
            $patchedCflags = (Invoke-Checked $pc --cflags '--' vips) -join ' '
            $patchedLibs = ((Invoke-Checked $pc --libs '--' vips) -join ' ').Trim()
            if (![string]::Equals($patchedCflags, $cflags, [StringComparison]::Ordinal) -or
                ![string]::Equals($patchedLibs, $expectedLibs, [StringComparison]::Ordinal)) {
                throw 'Expected only -lintl to disappear from the dynamic vips link flags'
            }
            Write-Host 'PASS pinned GLib public Libs: removed only -lintl from dynamic vips flags; cflags and relocation unchanged'

            # Upstream ships COFF import archives as lib*.lib. Give GNU ld
            # its -l names on a separate search path, without editing the archives.
            New-Item -ItemType Directory -Path $imports | Out-Null
            foreach ($import in Get-ChildItem -LiteralPath $lib -File -Filter 'lib*.lib') {
                Copy-Item -LiteralPath $import.FullName -Destination (Join-Path $imports "$($import.BaseName).dll.a")
            }
            Add-Content -LiteralPath $env:GITHUB_ENV -Value "PHOTO_WINDOWS_WORK=$work"
        } else {
            $patched = Get-PatchedGlibPc ($pcEncoding.GetString([IO.File]::ReadAllBytes($originalGlibPc)))
            $actual = $pcEncoding.GetString([IO.File]::ReadAllBytes($glibPc))
            if (![string]::Equals($actual, $patched, [StringComparison]::Ordinal)) {
                throw 'Expected patched GLib pkg-config working copy from Packages'
            }
            Assert-VipsRelocation $pc $vips
            $libs = (Invoke-Checked $pc --libs '--' vips) -join ' '
            if ($libs -cmatch '(?<!\S)-lintl(?!\S)') { throw 'Unexpected -lintl in Worker dynamic vips link flags' }

            Set-Location (Join-Path $PSScriptRoot '../db/photo-worker')
            Invoke-Checked $go mod download
            $env:GOPROXY = 'off'
            Invoke-Checked $go mod verify
            $env:CGO_LDFLAGS = "-L$($imports.Replace('\', '/')) -static-libgcc"
            $worker = Join-Path $work 'photo-worker.exe'
            $tests = Join-Path $work 'photo-worker-tests.exe'
            $check = Join-Path $work 'photo-check.exe'
            Invoke-Checked $go build -trimpath -o $worker .
            Invoke-Checked $go vet ./...
            Invoke-Checked $go test -c -o $tests .
            $env:CGO_ENABLED = '0'
            Invoke-Checked $go vet ../../probes/photo-platform.go
            Invoke-Checked $go build -trimpath -o $check ../../probes/photo-platform.go

            # Neither the test executable nor the CLI children can search the
            # compiler or pkgconf paths at runtime.
            $env:Path = $dllDir
            $scratch = (New-Item -ItemType Directory -Path (Join-Path $work 'scratch')).FullName
            Set-Location $scratch
            Test-StartupModules $worker $dllDir $scratch
            Invoke-Checked $tests '-test.v' '-test.count=1' '-test.timeout=3m' `
                '-test.run=^(TestJPEGOrientsOnceAndStripsPrivateMetadata|TestPNGDepthAlphaMetadataAndVariants|TestEmbeddedICCConvertedAndStripped)$'
            Invoke-Checked $check -dll-dir $dllDir $worker
        }
    }
}
