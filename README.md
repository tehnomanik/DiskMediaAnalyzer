<p align="center">
  <img src="build/appicon.png" alt="Disk & Media Analyzer" width="128" height="128" />
</p>

<h1 align="center">Disk &amp; Media Analyzer</h1>

<p align="center">
  A fast, lightweight desktop application built with <strong>Go + Wails v2</strong> to analyze hard drive folder sizes and inspect movie &amp; TV show collections for <strong>x264 ➔ x265 (HEVC)</strong> migration.
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="License: MIT" /></a>
</p>

## Screenshots

### Disk Space Analyzer
![Disk Space Analyzer](docs/screenshots/disk-analyzer.jpg)

### Media Collection (x264 ➔ x265)
![Media Collection Analyzer](docs/screenshots/media-analyzer.jpg)

## Features

### Disk Space Analyzer
- Recursive directory traversal with permission-error resilience and symlink/junction loop avoidance.
- **Storage Breakdown by Category**: Color-coded segmented bar and legend across Videos, Archives/Disk Images, Audio, Documents/Code, System/Apps, Images, and Other.
- **Top 100 Largest Files Drawer**: Interactive modal showcasing the 100 largest files across the scanned tree with one-click Reveal and Open actions.
- **In-Memory Navigation Cache**: Instant breadcrumb, drill-down, and parent navigation without redundant rescans.
- Sortable table with live search filtering and human-readable sizes.

### Media Collection (x264 ➔ x265) Assistant
- Automatic detection of movie titles and TV show seasons (`S01`, `S02`).
- **Native Deep Container Inspection**: Parses MKV (EBML/Matroska) and MP4 (`moov`/`trak`/`mdia`/`stbl`) headers directly in Go — no FFmpeg required.
- Detects video codecs (`x264/AVC` vs `x265/HEVC`), resolutions (`4K`, `1080p`, `720p`, `SD`), and audio formats/channels (`7.1`, `5.1`, `Stereo`, `DTS`, `AC3`, `TrueHD`, `AAC`).
- Real-time estimated space savings calculation (~45% expected reduction).
- Filter by codec (default: **All Codecs**), resolution, and live title search.
- Direct OS file explorer reveal, media playback, and CSV export of x264 migration candidates.

## Project Structure

```text
DiskMediaAnalyzer/
├── main.go                 # Wails app entry point & window configuration
├── app.go                  # Backend API bindings exposed to the frontend
├── platform_*.go           # OS-specific drive, explorer, and open helpers
├── scanner/scanner.go      # Recursive disk space & category scanner
├── media/media.go          # Native MKV/MP4 container & codec inspector
├── frontend/dist/          # Embedded HTML5/CSS3/ES6 UI (index.html, app.js, style.css)
├── build/                  # App icons, Windows manifest/installer, macOS plist
├── wails.json              # Wails project configuration
├── go.mod / go.sum         # Go module dependencies
└── LICENSE                 # MIT License
```

## Build Instructions

### Windows
```powershell
go build -tags desktop,production -ldflags "-s -w -H windowsgui" -o DiskMediaAnalyzer.exe .
```
*(Or using Wails CLI: `wails build -s -o DiskMediaAnalyzer.exe`)*

### Linux (Debian, Ubuntu, Fedora, Arch)

**Prerequisites:**
- **Debian 12+ / Ubuntu 23.04+ / Linux Mint 22+**:
  ```bash
  sudo apt update && sudo apt install -y libgtk-3-dev libwebkit2gtk-4.1-dev pkg-config build-essential
  ```
- **Debian 11 / Ubuntu 20.04–22.04**:
  ```bash
  sudo apt update && sudo apt install -y libgtk-3-dev libwebkit2gtk-4.0-dev pkg-config build-essential
  ```
- **Fedora / RHEL**:
  ```bash
  sudo dnf install -y gtk3-devel webkit2gtk4.1-devel
  ```
- **Arch Linux**:
  ```bash
  sudo pacman -S gtk3 webkit2gtk-4.1
  ```

**Build:**
```bash
wails build -s -o DiskMediaAnalyzer -tags webkit2_41
```

## Releases & Versioning

Tagged releases (`v*.*.*`) automatically trigger [`.github/workflows/release.yml`](.github/workflows/release.yml) to test and publish Windows (`amd64`) and Linux (`amd64`) binaries along with `SHA256SUMS.txt`:

```powershell
git tag v1.0.0
git push origin v1.0.0
```

> **Windows SmartScreen Note:** Unsigned open-source binaries may trigger *"Windows protected your PC"* on first launch. Click **More info → Run anyway**, verify the checksum against `SHA256SUMS.txt`, or build directly from source above.

## License

This project is licensed under the **MIT License** — see the [LICENSE](LICENSE) file for details.
