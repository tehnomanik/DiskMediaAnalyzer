// State Management
let currentDiskData = null;
let currentDiskFiltered = [];
let diskSortCol = "size";
let diskSortAsc = false;
const diskScanCache = new Map();

function normalizePath(p) {
    if (!p) return "";
    let s = p.trim().replace(/\//g, "\\");
    if (s.length === 2 && s[1] === ':') s += "\\";
    if (s.length > 3 && s.endsWith("\\")) s = s.slice(0, -1);
    return s.toLowerCase();
}

let currentMediaData = null;
let currentMediaFiltered = [];
let mediaSortCol = "fileSize";
let mediaSortAsc = false;

// Initialize on page load
window.addEventListener("DOMContentLoaded", () => {
    initDefaultPath();
    setStatus(false, "Ready. Enter a folder or browse, then click 'Scan Disk' or 'Analyze Collection'.");
});

// Helper to safely get Wails App backend
function getBackend() {
    if (window.go && window.go.main && window.go.main.App) {
        return window.go.main.App;
    }
    return null;
}

// Tab Switching
function switchTab(tab) {
    document.querySelectorAll(".tab-btn").forEach(btn => btn.classList.remove("active"));
    document.querySelectorAll(".tab-content").forEach(sec => sec.classList.remove("active"));

    if (tab === "disk") {
        document.getElementById("tabBtnDisk").classList.add("active");
        document.getElementById("diskTab").classList.add("active");
    } else {
        document.getElementById("tabBtnMedia").classList.add("active");
        document.getElementById("mediaTab").classList.add("active");
    }
}

// -------------------------------------------------------------------------
// Tab 1: Disk Analyzer Functions
// -------------------------------------------------------------------------
async function initDefaultPath() {
    const backend = getBackend();
    if (!backend || !backend.GetSystemDrives) return;

    try {
        const drives = await backend.GetSystemDrives();
        // On Linux / non-Windows, adapt default input path if it's currently Windows C:\
        const input = document.getElementById("diskPathInput");
        if (input && (input.value === "C:\\" || !input.value) && drives && drives.length > 0 && !drives[0].path.includes(":\\")) {
            input.value = drives[0].path;
            const bc = document.getElementById("breadcrumbs");
            if (bc) bc.innerHTML = `<span class="crumb active">${escapeHtml(drives[0].path)}</span>`;
        }
    } catch (e) {
        console.error("Error initializing default path:", e);
    }
}

async function browseDiskFolder() {
    const backend = getBackend();
    if (!backend) return;

    const path = await backend.BrowseFolder("Select Folder or Drive to Scan");
    if (path) {
        document.getElementById("diskPathInput").value = path;
        setStatus(false, `Selected ${path}. Click 'Scan Disk' to begin.`);
    }
}

function navigateUp() {
    if (currentDiskData && currentDiskData.parentPath) {
        document.getElementById("diskPathInput").value = currentDiskData.parentPath;
        startDiskScan(currentDiskData.parentPath, false);
    }
}

async function startDiskScan(targetPath, forceRefresh = false) {
    const rawPath = targetPath || document.getElementById("diskPathInput").value.trim();
    if (!rawPath) return;

    document.getElementById("diskPathInput").value = rawPath;
    const key = normalizePath(rawPath);

    // Instant In-Memory Cache Lookup (0ms navigation on back / breadcrumbs / previously scanned folders)
    if (!forceRefresh && diskScanCache.has(key)) {
        const cached = diskScanCache.get(key);
        currentDiskData = cached;

        updateBreadcrumbs(cached.currentPath || rawPath);
        document.getElementById("btnUp").disabled = !cached.parentPath;

        filterDiskTable();
        renderDiskExtras(cached);
        setStatus(false, `Loaded from cache (0 ms) | Total: ${cached.totalDisplay} across ${cached.entries ? cached.entries.length : 0} items`);
        const extra = document.getElementById("statusExtra");
        if (extra) {
            extra.textContent = `Items: ${cached.entries ? cached.entries.length : 0}  |  Total: ${cached.totalDisplay}  |  Cached (0 ms)`;
        }
        return;
    }

    const backend = getBackend();
    if (!backend) return;

    setStatus(true, `Scanning directory: ${rawPath}...`);
    document.getElementById("btnScanDisk").disabled = true;

    try {
        const result = await backend.ScanDisk(rawPath);
        currentDiskData = result;

        // Save in navigation cache
        diskScanCache.set(key, result);
        if (result.currentPath) {
            diskScanCache.set(normalizePath(result.currentPath), result);
        }

        updateBreadcrumbs(result.currentPath);
        document.getElementById("btnUp").disabled = !result.parentPath;

        filterDiskTable();
        renderDiskExtras(result);
        const durationText = result.scanDurationDisplay || "00:00";
        setStatus(false, `Scan complete! Total: ${result.totalDisplay} across ${result.entries ? result.entries.length : 0} items | Time: ${durationText}`);
        const extra = document.getElementById("statusExtra");
        if (extra) {
            extra.textContent = `Items: ${result.entries ? result.entries.length : 0}  |  Total: ${result.totalDisplay}  |  Time: ${durationText}`;
        }
    } catch (e) {
        setStatus(false, `Scan error: ${e}`);
    } finally {
        document.getElementById("btnScanDisk").disabled = false;
    }
}

function updateBreadcrumbs(fullPath) {
    const container = document.getElementById("breadcrumbs");
    const parts = fullPath.split(/[\/\\]+/).filter(Boolean);

    let html = "";
    let accumulated = "";

    parts.forEach((p, idx) => {
        if (idx === 0) {
            accumulated = p + "\\";
        } else {
            accumulated += p + "\\";
        }

        const safePath = accumulated.replace(/\\/g, "\\\\");
        html += `<span class="crumb" onclick="startDiskScan('${safePath}', false)">${p}</span>`;
        if (idx < parts.length - 1) {
            html += `<span class="crumb-separator">&gt;</span>`;
        }
    });

    container.innerHTML = html;
}

function filterDiskTable() {
    if (!currentDiskData || !currentDiskData.entries) return;

    const query = document.getElementById("diskFilterInput").value.toLowerCase();
    currentDiskFiltered = currentDiskData.entries.filter(e => 
        e.name.toLowerCase().includes(query)
    );

    sortAndRenderDiskTable();
}

function sortDiskTable(column) {
    if (diskSortCol === column) {
        diskSortAsc = !diskSortAsc;
    } else {
        diskSortCol = column;
        diskSortAsc = column === "name";
    }

    // Update arrows
    ["name", "size", "percent", "fileCount"].forEach(col => {
        const el = document.getElementById(`sort-${col}`);
        if (el) el.textContent = col === diskSortCol ? (diskSortAsc ? "▲" : "▼") : "";
    });

    sortAndRenderDiskTable();
}

function sortAndRenderDiskTable() {
    currentDiskFiltered.sort((a, b) => {
        let valA = a[diskSortCol];
        let valB = b[diskSortCol];
        if (typeof valA === "string") {
            return diskSortAsc ? valA.localeCompare(valB) : valB.localeCompare(valA);
        }
        return diskSortAsc ? valA - valB : valB - valA;
    });

    const tbody = document.getElementById("diskTableBody");
    if (currentDiskFiltered.length === 0) {
        tbody.innerHTML = `<tr><td colspan="5" class="empty-state">No matching folders or files found.</td></tr>`;
        document.getElementById("diskTableSummary").textContent = "0 items";
        return;
    }

    let totalFilteredSize = currentDiskFiltered.reduce((acc, cur) => acc + cur.size, 0);
    document.getElementById("diskTableSummary").textContent = 
        `${currentDiskFiltered.length} items (${formatBytes(totalFilteredSize)})`;

    tbody.innerHTML = currentDiskFiltered.map(e => {
        const safePath = e.path.replace(/\\/g, "\\\\");
        const icon = e.isDir ? "📁" : "📄";
        const clickHandler = e.isDir ? `ondblclick="startDiskScan('${safePath}', false)"` : "";

        return `
            <tr ${clickHandler} class="${e.isDir ? "row-folder" : ""}">
                <td>
                    <span style="margin-right:6px;">${icon}</span>
                    <strong style="color: ${e.isDir ? '#38bdf8' : '#f8fafc'}">${escapeHtml(e.name)}</strong>
                </td>
                <td><span class="size-val">${e.sizeDisplay}</span></td>
                <td>
                    <div class="pct-cell">
                        <div class="pct-track">
                            <div class="pct-fill" style="width: ${Math.min(100, e.percent)}%"></div>
                        </div>
                        <span class="pct-val">${e.percent.toFixed(1)}%</span>
                    </div>
                </td>
                <td style="color: #94a3b8">${e.itemsDisplay}</td>
                <td>
                    <button class="btn-icon" title="Reveal in File Explorer" onclick="openExplorer('${safePath}')">📂 Reveal</button>
                    ${e.isDir ? `<button class="btn-icon" title="Open Folder" onclick="startDiskScan('${safePath}', false)">➡️ Open</button>` : `<button class="btn-icon" title="Launch File" onclick="openFile('${safePath}')">▶ Run</button>`}
                </td>
            </tr>
        `;
    }).join("");
}

// -------------------------------------------------------------------------
// Tab 2: Media Analyzer Functions
// -------------------------------------------------------------------------
async function browseMediaFolder() {
    const backend = getBackend();
    if (!backend) return;

    const path = await backend.BrowseFolder("Select Movie or TV Show Directory");
    if (path) {
        document.getElementById("mediaPathInput").value = path;
        setStatus(false, `Selected ${path}. Click 'Analyze Collection' to begin.`);
    }
}

async function startMediaScan() {
    const folder = document.getElementById("mediaPathInput").value.trim();
    if (!folder) {
        setStatus(false, "Please select or enter a Movie/TV collection directory first.");
        return;
    }

    const backend = getBackend();
    if (!backend) return;

    setStatus(true, `Analyzing video collection in: ${folder}...`);
    document.getElementById("btnScanMedia").disabled = true;

    try {
        const result = await backend.ScanMedia(folder);
        currentMediaData = result;

        // Update KPIs
        document.getElementById("kpiTotal").textContent = `${result.totalCount} files`;
        document.getElementById("kpiTotalSize").textContent = `${result.totalDisplay} analyzed`;

        document.getElementById("kpiX264").textContent = `${result.x264Count} files`;
        document.getElementById("kpiX264Size").textContent = `${result.x264Display} to re-encode`;

        document.getElementById("kpiX265").textContent = `${result.x265Count} files`;
        document.getElementById("kpiX265Size").textContent = `${result.x265Display} modern HEVC`;

        document.getElementById("kpiSavings").textContent = `~${result.estSavingsDisplay}`;

        filterMediaTable();
        const durationText = result.scanDurationDisplay || "00:00";
        setStatus(false, `Media scan complete: ${result.totalCount} video files analyzed in ${folder} | Time: ${durationText}`);
        const extra = document.getElementById("statusExtra");
        if (extra) {
            extra.textContent = `Files: ${result.totalCount}  |  Total: ${result.totalDisplay}  |  Time: ${durationText}`;
        }
    } catch (e) {
        setStatus(false, `Media scan error: ${e}`);
    } finally {
        document.getElementById("btnScanMedia").disabled = false;
    }
}

function filterMediaTable() {
    if (!currentMediaData || !currentMediaData.items) return;

    const codecFilter = document.getElementById("mediaCodecFilter").value;
    const resFilter = document.getElementById("mediaResFilter").value;
    const query = document.getElementById("mediaFilterInput").value.toLowerCase();

    currentMediaFiltered = currentMediaData.items.filter(m => {
        // Codec filter
        if (codecFilter === "x264" && !m.isX264) return false;
        if (codecFilter === "x265" && !m.isX265) return false;
        if (codecFilter === "other" && (m.isX264 || m.isX265)) return false;

        // Resolution filter
        if (resFilter !== "all") {
            if (resFilter === "4K" && !m.resolution.includes("4K") && !m.resolution.includes("2160")) return false;
            if (resFilter === "1080p" && !m.resolution.includes("1080")) return false;
            if (resFilter === "720p" && !m.resolution.includes("720")) return false;
            if (resFilter === "SD" && !m.resolution.includes("480") && !m.resolution.includes("SD")) return false;
        }

        // Search text
        if (query && !m.title.toLowerCase().includes(query) && !m.fileName.toLowerCase().includes(query)) {
            return false;
        }

        return true;
    });

    sortAndRenderMediaTable();
}

function sortMediaTable(column) {
    if (mediaSortCol === column) {
        mediaSortAsc = !mediaSortAsc;
    } else {
        mediaSortCol = column;
        mediaSortAsc = column === "title";
    }

    ["title", "season", "videoCodec", "resolution", "audioDisplay", "fileSize"].forEach(col => {
        const el = document.getElementById(`m-sort-${col}`);
        if (el) el.textContent = col === mediaSortCol ? (mediaSortAsc ? "▲" : "▼") : "";
    });

    sortAndRenderMediaTable();
}

function sortAndRenderMediaTable() {
    currentMediaFiltered.sort((a, b) => {
        let valA = a[mediaSortCol];
        let valB = b[mediaSortCol];
        if (typeof valA === "string") {
            return mediaSortAsc ? valA.localeCompare(valB) : valB.localeCompare(valA);
        }
        return mediaSortAsc ? valA - valB : valB - valA;
    });

    const tbody = document.getElementById("mediaTableBody");
    if (currentMediaFiltered.length === 0) {
        tbody.innerHTML = `<tr><td colspan="8" class="empty-state">No videos matching selected filters.</td></tr>`;
        return;
    }

    tbody.innerHTML = currentMediaFiltered.map(m => {
        const safePath = m.fullPath.replace(/\\/g, "\\\\");
        let badgeClass = "badge-other";
        if (m.isX264) badgeClass = "badge-x264";
        if (m.isX265) badgeClass = "badge-x265";

        return `
            <tr class="${m.isX264 ? "row-x264" : ""}">
                <td><strong>${escapeHtml(m.title)}</strong></td>
                <td style="color: #94a3b8">${escapeHtml(m.season || "-")}</td>
                <td><span class="badge ${badgeClass}">${escapeHtml(m.videoCodec)}</span></td>
                <td><span style="color: #cbd5e1">${escapeHtml(m.resolution)}</span></td>
                <td style="color: #94a3b8">${escapeHtml(m.audioDisplay)}</td>
                <td><span class="size-val">${m.sizeDisplay}</span></td>
                <td style="color: #64748b; font-size: 11px; max-width: 250px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;" title="${escapeHtml(m.fileName)}">${escapeHtml(m.fileName)}</td>
                <td>
                    <button class="btn-icon" title="Show in File Explorer" onclick="openExplorer('${safePath}')">📂 Reveal</button>
                    <button class="btn-icon" title="Play with Default Player" onclick="openFile('${safePath}')">▶ Play</button>
                </td>
            </tr>
        `;
    }).join("");
}

async function exportX264Csv() {
    const backend = getBackend();
    if (!backend || !backend.ExportX264Csv) return;

    setStatus(true, "Generating x264 migration CSV report...");
    try {
        const outPath = await backend.ExportX264Csv();
        setStatus(false, `Successfully exported CSV to: ${outPath}`);
    } catch (e) {
        setStatus(false, `Export failed: ${e}`);
    }
}

// -------------------------------------------------------------------------
// Shared Actions & Utilities
// -------------------------------------------------------------------------
function openExplorer(path) {
    const backend = getBackend();
    if (backend && backend.OpenInExplorer) {
        backend.OpenInExplorer(path);
    }
}

function openFile(path) {
    const backend = getBackend();
    if (backend && backend.OpenFile) {
        backend.OpenFile(path);
    }
}

function setStatus(loading, text) {
    const spinner = document.getElementById("statusSpinner");
    const statusText = document.getElementById("statusText");

    if (loading) {
        spinner.classList.remove("hidden");
    } else {
        spinner.classList.add("hidden");
    }
    statusText.textContent = text;
}

function formatBytes(bytes) {
    if (bytes === 0) return "0 B";
    const k = 1024;
    const sizes = ["B", "KB", "MB", "GB", "TB"];
    const i = Math.floor(Math.log(bytes) / Math.log(k));
    return parseFloat((bytes / Math.pow(k, i)).toFixed(2)) + " " + sizes[i];
}

function escapeHtml(str) {
    if (!str) return "";
    return str
        .replace(/&/g, "&amp;")
        .replace(/</g, "&lt;")
        .replace(/>/g, "&gt;")
        .replace(/"/g, "&quot;")
        .replace(/'/g, "&#039;");
}

/* -------------------------------------------------------------------------
   Category Breakdown Bar & Top 20 Files
   ------------------------------------------------------------------------- */
function renderDiskExtras(data) {
    if (!data) return;
    renderCategoryBreakdown(data.categories);
    renderTopFilesButton(data.topFiles, data.currentPath);
}

function renderCategoryBreakdown(categories) {
    const container = document.getElementById("categoryContainer");
    const bar = document.getElementById("categoryBar");
    const legend = document.getElementById("categoryLegend");
    if (!container || !bar || !legend) return;

    if (!categories || categories.length === 0) {
        container.style.display = "none";
        return;
    }

    container.style.display = "block";

    // Render bar segments
    let barHtml = "";
    categories.forEach(cat => {
        if (cat.percent > 0) {
            const title = `${cat.name}: ${cat.bytesDisplay} (${cat.percent.toFixed(1)}%)`;
            barHtml += `<div class="category-segment" style="width: ${cat.percent}%; background: ${cat.color};" title="${escapeHtml(title)}"></div>`;
        }
    });
    bar.innerHTML = barHtml;

    // Render legend
    let legendHtml = "";
    categories.forEach(cat => {
        if (cat.percent > 0.4) {
            legendHtml += `
                <div class="legend-item" title="${cat.bytesDisplay}">
                    <span class="legend-dot" style="background: ${cat.color};"></span>
                    <span>${escapeHtml(cat.name)}</span>
                    <span class="legend-pct">${cat.percent.toFixed(1)}% (${cat.bytesDisplay})</span>
                </div>
            `;
        }
    });
    legend.innerHTML = legendHtml;
}

function renderTopFilesButton(topFiles, currentPath) {
    const btn = document.getElementById("btnTopFiles");
    if (!btn) return;
    if (topFiles && topFiles.length > 0) {
        btn.style.display = "inline-flex";
        btn.innerHTML = `⚡ Top ${topFiles.length} Largest Files`;
    } else {
        btn.style.display = "none";
    }
}

function toggleTopFilesModal(show) {
    const modal = document.getElementById("topFilesModal");
    if (!modal) return;

    if (show === undefined) {
        show = modal.style.display === "none";
    }

    if (show) {
        modal.style.display = "flex";
        renderTopFilesTable();
    } else {
        modal.style.display = "none";
    }
}

function getFileIcon(ext) {
    if (!ext) return "📄";
    ext = ext.toLowerCase();
    if ([".mkv", ".mp4", ".avi", ".mov", ".wmv", ".m4v", ".webm", ".ts"].includes(ext)) return "🎬";
    if ([".zip", ".rar", ".7z", ".tar", ".gz", ".iso", ".img", ".vmdk", ".vdi", ".vhdx"].includes(ext)) return "📦";
    if ([".mp3", ".flac", ".wav", ".aac", ".ogg", ".m4a"].includes(ext)) return "🎵";
    if ([".exe", ".dll", ".sys", ".msi"].includes(ext)) return "⚙️";
    if ([".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp"].includes(ext)) return "🖼️";
    return "📄";
}

function renderTopFilesTable() {
    const tbody = document.getElementById("topFilesBody");
    const sub = document.getElementById("topFilesSub");
    if (!tbody || !currentDiskData) return;

    const topFiles = currentDiskData.topFiles || [];
    if (sub) {
        sub.textContent = `Scanned in ${currentDiskData.currentPath || ""} (${topFiles.length} files found)`;
    }

    if (topFiles.length === 0) {
        tbody.innerHTML = `<tr><td colspan="5" class="empty-state">No large files found.</td></tr>`;
        return;
    }

    tbody.innerHTML = topFiles.map((f, idx) => {
        const safePath = f.path.replace(/\\/g, "\\\\");
        const rankClass = idx === 0 ? "rank-1" : (idx === 1 ? "rank-2" : (idx === 2 ? "rank-3" : ""));
        const icon = getFileIcon(f.extension);
        const dirName = f.path.substring(0, f.path.lastIndexOf("\\")) || f.path;

        return `
            <tr>
                <td style="text-align: center;"><span class="rank-badge ${rankClass}">${idx + 1}</span></td>
                <td>
                    <span style="margin-right: 6px;">${icon}</span>
                    <strong style="color: #f8fafc;">${escapeHtml(f.name)}</strong>
                </td>
                <td><span class="size-val" style="color: #38bdf8;">${f.sizeDisplay}</span></td>
                <td><span class="file-loc" title="${escapeHtml(f.path)}">${escapeHtml(dirName)}</span></td>
                <td>
                    <button class="btn-icon" title="Reveal in File Explorer" onclick="revealInExplorer('${safePath}')">📁 Reveal</button>
                    <button class="btn-icon" title="Launch File" onclick="openFile('${safePath}')">▶ Run</button>
                </td>
            </tr>
        `;
    }).join("");
}

// Close modal on Escape key
window.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
        toggleTopFilesModal(false);
    }
});
