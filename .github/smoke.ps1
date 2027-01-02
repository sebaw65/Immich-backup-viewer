# Runs the real exe beside a small backup on Windows: window, API, clean exit, backup unchanged.
$ErrorActionPreference = 'Stop'
$out = Join-Path $PWD 'smoke'; New-Item -ItemType Directory -Force $out | Out-Null
$exe = Join-Path $PWD 'BackupViewer.exe'
Add-Type -AssemblyName System.Drawing, System.Windows.Forms
function Check($ok, $what) { if (-not $ok) { throw "FAILED: $what" }; Write-Host "ok: $what" }

# Immich's default layout on its own drive letter, exe in the root of the drive
$disk = Join-Path $env:RUNNER_TEMP 'photo backup ąęł'
$media = Join-Path $disk 'immich-app\library'
$uid = '11111111-1111-4111-8111-111111111111'
New-Item -ItemType Directory -Force "$media\upload\$uid", "$media\thumbs\$uid", "$media\library\admin", "$media\backups" | Out-Null
$assets = @(); $files = @()
1..30 | ForEach-Object {
  $id = 'aaaaaaaa-0000-4000-8000-{0:d12}' -f $_
  $bmp = New-Object System.Drawing.Bitmap 800, 600
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.Clear([System.Drawing.Color]::FromArgb(40 + $_ * 6, 120, 220 - $_ * 5)); $g.Dispose()
  $bmp.Save("$media\upload\$uid\$id.jpg", [System.Drawing.Imaging.ImageFormat]::Jpeg)
  if ($_ -gt 5) { # the first five have to be generated
    $bmp.Save("$media\thumbs\$uid\$id.jpg", [System.Drawing.Imaging.ImageFormat]::Jpeg)
    $files += "$id`tthumbnail`t/data/thumbs/$uid/$id.jpg"
  }
  $bmp.Dispose()
  $t = '2026-11-{0:d2} 10:00:00+00' -f $_
  $assets += "$id`t$uid`tIMAGE`t/data/upload/$uid/$id.jpg`tzdjęcie $_.jpg`t$t`t$t`ttimeline`t800`t600`tactive"
}
$sql = @('COPY public."user" (id, email, name, "createdAt") FROM stdin;', "$uid`ta@example.com`tTester`t2023-01-01 00:00:00+00", '\.',
  'COPY public.asset (id, "ownerId", type, "originalPath", "originalFileName", "fileCreatedAt", "localDateTime", visibility, width, height, status) FROM stdin;') +
  $assets + @('\.', 'COPY public.asset_file ("assetId", type, path) FROM stdin;') + $files + @('\.', '')
$gz = New-Object System.IO.Compression.GZipStream ([System.IO.File]::Create("$media\backups\immich-db-backup-20261201T020000-v4.0.1-pg18.sql.gz")), ([System.IO.Compression.CompressionMode]::Compress)
$bytes = [System.Text.Encoding]::UTF8.GetBytes($sql -join "`n"); $gz.Write($bytes, 0, $bytes.Length); $gz.Dispose()
Copy-Item $exe $disk
subst.exe X: $disk
$hash = { (Get-ChildItem X:\immich-app -Recurse -File | Sort-Object FullName | ForEach-Object { "$($_.FullName) $($_.LastWriteTimeUtc.Ticks) $((Get-FileHash $_.FullName).Hash)" }) -join "`n" }
$before = & $hash

function Screenshot($name) {
  $b = [System.Windows.Forms.Screen]::PrimaryScreen.Bounds
  $shot = New-Object System.Drawing.Bitmap $b.Width, $b.Height
  $g = [System.Drawing.Graphics]::FromImage($shot); $g.CopyFromScreen(0, 0, 0, 0, $shot.Size)
  $shot.Save((Join-Path $out "$name.png")); $g.Dispose(); $shot.Dispose()
}
function Browsers { @(Get-CimInstance Win32_Process -Filter "Name='msedge.exe' OR Name='chrome.exe'" | Where-Object { $_.CommandLine -like '*BackupViewer-data*' }) }

try {
  foreach ($round in 1, 2) { # import, then start from the index
    $p = Start-Process X:\BackupViewer.exe -PassThru
    $run = $null
    for ($i = 0; $i -lt 60 -and -not $run; $i++) { Start-Sleep 1; if (Test-Path X:\BackupViewer-data\running.json) { $run = Get-Content X:\BackupViewer-data\running.json -Raw | ConvertFrom-Json } }
    Check $run "round ${round}: server started"
    $h = @{ 'X-Viewer-Key' = $run.Key }
    for ($i = 0; $i -lt 30; $i++) { $st = Invoke-RestMethod "$($run.URL)/_viewer/status" -Headers $h; if ($st.state -ne 'loading') { break }; Start-Sleep 1 }
    Write-Host ($st | ConvertTo-Json -Depth 5)
    Check ($st.state -eq 'ready') "round ${round}: backup found and loaded"
    Check ($st.media -eq 'X:\immich-app\library') "round ${round}: media folder"
    foreach ($n in 1, 20) {
      $r = Invoke-WebRequest "$($run.URL)/api/assets/$('aaaaaaaa-0000-4000-8000-{0:d12}' -f $n)/thumbnail?size=thumbnail" -Headers $h
      Check ($r.StatusCode -eq 200 -and $r.RawContentLength -gt 500) "round ${round}: thumbnail $n"
    }
    Start-Sleep 25
    Screenshot "round$round"
    $b = Browsers
    Check ($b.Count -gt 0) "round ${round}: browser window started"
    Write-Host ($b | ForEach-Object { $_.CommandLine } | Select-Object -First 1)
    $second = Start-Process X:\BackupViewer.exe -PassThru
    Check ($second.WaitForExit(10000)) "round ${round}: second copy hands over"
    Start-Sleep 5
    # close the windows the way a person does
    Browsers | ForEach-Object { $w = Get-Process -Id $_.ProcessId -ErrorAction SilentlyContinue; while ($w -and $w.MainWindowHandle -ne 0) { $w.CloseMainWindow() | Out-Null; Start-Sleep 2; $w = Get-Process -Id $_.ProcessId -ErrorAction SilentlyContinue } }
    Check ($p.WaitForExit(40000)) "round ${round}: program ends after its window"
    Start-Sleep 5
    $left = Browsers
    Write-Host "browser processes left: $($left.Count)"
    Check ($left.Count -eq 0) "round ${round}: nothing keeps the drive busy"
    Check (-not (Test-Path X:\BackupViewer-data\running.json)) "round ${round}: cleaned up"
  }
  Check ((& $hash) -eq $before) 'backup unchanged'
} finally {
  Screenshot 'end'
  Copy-Item X:\BackupViewer-data\log.txt $out -ErrorAction SilentlyContinue
  Get-Content X:\BackupViewer-data\log.txt -ErrorAction SilentlyContinue
  Get-Process BackupViewer -ErrorAction SilentlyContinue | Stop-Process -Force
  subst.exe X: /D
}
