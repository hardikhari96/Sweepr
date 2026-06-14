# Sweepr

**Sweep up the junk. Keep what matters.**

Sweepr is a tiny, safe disk-cache cleaner for Windows, written in Go. It opens a
clean web UI that shows you exactly how much space each application's cache is
using — npm, Yarn, pip, Gradle, Chrome, Firefox, VS Code, NVIDIA, Temp, the Recycle
Bin and more — and lets you reclaim it with a single click, per app or all at once.

It only touches well-known, **auto-regenerating** caches, skips files that are in
use, and refuses to touch system or personal files — so it's safe to run anytime.
Single dependency-free binary (~9 MB), with an optional weekly scheduled task so
your disk stays clean automatically. No bloat, no telemetry, no admin required.

## The UI

Double-click the Desktop **Sweepr** shortcut (or run `sweepr.exe`). A browser tab
opens showing every app's cache size with per-app **Clean** buttons, a **Clean All**
button, total reclaimable space, and free disk space. Closing the small background
window stops it.

## What it cleans (safe by default)

- User Temp (`%LOCALAPPDATA%\Temp`) and Windows Temp (`%windir%\Temp`)
- Package-manager caches: **npm**, **Yarn**, **pip**, **Gradle**
- **NVIDIA** driver-download cache + shader cache
- **VS Code** caches
- **Chrome** caches — every profile
- **Firefox** disk cache — every profile (profile data is preserved)
- **Recycle Bin**

### Conditional rows (shown only when relevant)

- **Docker (unused)** — runs `docker system prune -f` (removes only dangling/stopped
  data) **and only when the Docker daemon is running**; skipped silently otherwise.
  Shown only if the `docker` CLI is installed. Does not compact the virtual disk
  (that needs admin).
- **Android SDK** — **scan-only**. It shows the size of `system-images`, `ndk`, and
  `ndk-bundle`, but is **never cleaned automatically** (they're re-downloadable but
  deleting them would break your builds). Clean it manually if you want the space.

### Aggressive (opt-in checkbox)

- **Playwright** browser binaries — re-download via `playwright install`
- **Claude** desktop VM bundle (~12 GB)
- **Chrome on-device AI model** (~4 GB) — Chrome re-downloads it when needed

It does **not** touch the Docker virtual disk (needs admin), auto-delete the Android
SDK, or remove any personal files.

## Command line

```powershell
sweepr.exe              # open the UI in the browser
sweepr.exe -clean       # headless: clean all safe groups and exit
sweepr.exe -clean -aggressive   # also clear Playwright + Claude VM + Chrome AI model
```

## Automatic weekly cleanup

A Windows scheduled task named **Sweepr** runs `sweepr.exe -clean` every **Sunday at
12:00 PM** (safe set only — no big re-downloads, no Android SDK). No tokens, no
interaction.

Inspect / change / remove it:

```powershell
Get-ScheduledTask -TaskName Sweepr            # view
Start-ScheduledTask -TaskName Sweepr          # run now
Unregister-ScheduledTask -TaskName Sweepr -Confirm:$false   # remove
```

## Build from source

Requires Go (`winget install GoLang.Go`):

```powershell
cd "$env:USERPROFILE\sweepr"
go build -ldflags "-H windowsgui" -o sweepr.exe
```

…or double-click `build.bat`.

## Use it on another Windows PC

Sweepr is a single self-contained binary — Go is only needed to build it, not to run
it. Copy `sweepr.exe` to any 64-bit Windows 10/11 machine and double-click. Missing
apps are simply skipped. (The scheduled task and shortcut are per-machine; re-run the
setup commands above to recreate them.)

> Tip: clean when Chrome/VS Code are closed to reclaim the most — open apps lock a
> few of their own cache files, which Sweepr safely skips.

## License

MIT
