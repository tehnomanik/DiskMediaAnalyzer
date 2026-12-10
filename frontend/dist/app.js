// State Management
let currentDiskData = null;
let currentDiskFiltered = [];
let diskSortCol = "size";
let diskSortAsc = false;
let currentScanTarget = "";
let diskScanToken = 0;

let currentMediaData = null;
let currentMediaFiltered = [];
let mediaSortCol = "fileSize";
let mediaSortAsc = false;
let mediaScanToken = 0;
let mediaScanActive = false;
let lastMediaProgressGen = 0;

// Initialize on page load
window.addEventListener("DOMContentLoaded", () => {
    initDefaultPath();
    initProgressEvents();
    setStatus(false, "Ready. Enter a folder or browse, then click 'Scan Disk' or 'Analyze Collection'.");
});

function initProgressEvents() {
    if (window.runtime && window.runtime.EventsOn) {
        window.runtime.EventsOn("disk:progress", (p) => {
            if (!p) return;
            const files = (p.filesScanned || 0).toLocaleString();
            const bytes = formatBytes(p.bytesScanned || 0);
            const skipped = p.skippedDirs > 0 ? ` | ${p.skippedDirs} protected skipped` : "";
            setStatus(true, `Scanning ${currentScanTarget}... ${files} files (${bytes})${skipped}`);
        });
        window.runtime.EventsOn("media:progress", (p) => {
            if (!p || !mediaScanActive) return;
            if (p.gen && p.gen < lastMediaProgressGen) return;
            if (p.gen) lastMediaProgressGen = p.gen;
            const analyzed = (p.analyzed || 0).toLocaleString();
            const discovered = (p.discovered || 0).toLocaleString();
            const cached = p.cacheHits > 0 ? ` (${p.cacheHits.toLocaleString()} cached)` : "";
            if (p.discoveryDone) {
                setStatus(true, `Analyzing media... ${analyzed} / ${discovered} files${cached}`);
            } else {
                setStatus(true, `Analyzing media... ${analyzed} analyzed (${discovered} found so far)${cached}`);
            }
        });
    }
}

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

function cancelDiskScan() {
    const backend = getBackend();
    if (backend && backend.CancelDiskScan) {
        backend.CancelDiskScan();
        setStatus(true, "Cancelling disk scan...");
    }
}

async function startDiskScan(targetPath, forceRefresh = false) {
    const rawPath = targetPath || document.getElementById("diskPathInput").value.trim();
    if (!rawPath) return;

    const backend = getBackend();
    if (!backend) return;

    const myToken = ++diskScanToken;
    document.getElementById("diskPathInput").value = rawPath;
    currentScanTarget = rawPath;

    const btnScan = document.getElementById("btnScanDisk");
    const btnCancel = document.getElementById("btnCancelScan");

    setStatus(true, `Scanning directory: ${rawPath}...`);
    if (btnScan) btnScan.disabled = true;
    if (btnCancel) btnCancel.style.display = "inline-flex";

    try {
        const result = (forceRefresh && backend.RescanDisk)
            ? await backend.RescanDisk(rawPath)
            : await backend.ScanDisk(rawPath);

        // Drop stale responses superseded by a newer scan or drill-down click.
        if (myToken !== diskScanToken) {
            return;
        }

        if (result.cancelled) {
            setStatus(false, "Scan cancelled.");
            return;
        }

        if (result.error) {
            setStatus(false, `Scan error: ${result.error}`);
            return;
        }

        currentDiskData = result;
        updateBreadcrumbs(result.currentPath || rawPath);
        document.getElementById("btnUp").disabled = !result.parentPath;

        filterDiskTable();
        renderDiskExtras(result);

        const itemCount = result.entries ? result.entries.length : 0;
        const skippedText = result.skippedDirs > 0 ? ` | ${result.skippedDirs} protected skipped` : "";
        const extra = document.getElementById("statusExtra");

        if (result.fromTree) {
            setStatus(false, `Loaded from tree (0 ms) | Total: ${result.totalDisplay} across ${itemCount} items${skippedText}`);
            if (extra) {
                extra.textContent = `Items: ${itemCount}  |  Total: ${result.totalDisplay}  |  Cached (0 ms)`;
            }
        } else {
            const durationText = result.scanDurationDisplay || "00:00";
            setStatus(false, `Scan complete! Total: ${result.totalDisplay} across ${itemCount} items | Time: ${durationText}${skippedText}`);
            if (extra) {
                extra.textContent = `Items: ${itemCount}  |  Total: ${result.totalDisplay}  |  Time: ${durationText}`;
            }
        }
    } catch (e) {
        if (myToken === diskScanToken) {
            setStatus(false, `Scan error: ${e}`);
        }
    } finally {
        if (myToken === diskScanToken) {
            if (btnScan) btnScan.disabled = false;
            if (btnCancel) btnCancel.style.display = "none";
        }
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

function cancelMediaScan() {
    const backend = getBackend();
    if (backend && backend.CancelMediaScan) {
        backend.CancelMediaScan();
        setStatus(true, "Cancelling media scan...");
    }
}

async function startMediaScan(forceRescan = false) {
    const folder = document.getElementById("mediaPathInput").value.trim();
    if (!folder) {
        setStatus(false, "Please select or enter a Movie/TV collection directory first.");
        return;
    }

    const backend = getBackend();
    if (!backend) return;

    const myToken = ++mediaScanToken;
    mediaScanActive = true;

    const btnScan = document.getElementById("btnScanMedia");
    const btnRescan = document.getElementById("btnRescanMedia");
    const btnCancel = document.getElementById("btnCancelMedia");

    setStatus(true, `Analyzing video collection in: ${folder}...`);
    if (btnScan) btnScan.disabled = true;
    if (btnRescan) btnRescan.disabled = true;
    if (btnCancel) btnCancel.style.display = "inline-flex";

    try {
        const result = (forceRescan && backend.RescanMedia)
            ? await backend.RescanMedia(folder)
            : await backend.ScanMedia(folder);

        if (myToken !== mediaScanToken) {
            return;
        }

        if (result.cancelled) {
            setStatus(false, "Media scan cancelled.");
            return;
        }

        if (result.error) {
            setStatus(false, `Media scan error: ${result.error}`);
            return;
        }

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
        const cacheText = result.cacheHits > 0 ? ` | ${result.cacheHits.toLocaleString()} cached` : "";
        setStatus(false, `Media scan complete: ${result.totalCount} video files analyzed in ${folder} | Time: ${durationText}${cacheText}`);
        const extra = document.getElementById("statusExtra");
        if (extra) {
            extra.textContent = `Files: ${result.totalCount}  |  Total: ${result.totalDisplay}  |  Time: ${durationText}`;
        }
    } catch (e) {
        if (myToken === mediaScanToken) {
            setStatus(false, `Media scan error: ${e}`);
        }
    } finally {
        if (myToken === mediaScanToken) {
            mediaScanActive = false;
            if (btnScan) btnScan.disabled = false;
            if (btnRescan) btnRescan.disabled = false;
            if (btnCancel) btnCancel.style.display = "none";
        }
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
   Category Breakdown Bar & Top 100 Files
   ------------------------------------------------------------------------- */
function renderDiskExtras(data) {
    if (!data) return;
    renderCategoryBreakdown(data.categories);
    renderTopFilesButton(data);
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

function renderTopFilesButton(data) {
    const btn = document.getElementById("btnTopFiles");
    if (!btn) return;
    const hasEntries = data && data.entries && data.entries.length > 0;
    const hasTopFiles = data && data.topFiles && data.topFiles.length > 0;
    if (hasTopFiles) {
        btn.style.display = "inline-flex";
        btn.innerHTML = `⚡ Top ${data.topFiles.length} Largest Files`;
    } else if (hasEntries) {
        btn.style.display = "inline-flex";
        btn.innerHTML = `⚡ Top 100 Largest Files`;
    } else {
        btn.style.display = "none";
    }
}

async function toggleTopFilesModal(show) {
    const modal = document.getElementById("topFilesModal");
    if (!modal) return;

    if (show === undefined) {
        show = modal.style.display === "none";
    }

    if (!show) {
        modal.style.display = "none";
        return;
    }

    modal.style.display = "flex";

    if (currentDiskData && !currentDiskData.topFilesCached) {
        const backend = getBackend();
        if (backend && backend.GetSubtreeTopFiles) {
            const tbody = document.getElementById("topFilesBody");
            const sub = document.getElementById("topFilesSub");
            if (sub) sub.textContent = `Finding largest files in ${currentDiskData.currentPath || ""}...`;
            if (tbody) tbody.innerHTML = `<tr><td colspan="5" class="empty-state">Finding Top 100 largest files...</td></tr>`;

            const targetPath = currentDiskData.currentPath;
            try {
                const topFiles = await backend.GetSubtreeTopFiles(targetPath);
                if (currentDiskData && currentDiskData.currentPath === targetPath) {
                    currentDiskData.topFiles = topFiles || [];
                    currentDiskData.topFilesCached = true;
                    renderTopFilesButton(currentDiskData);
                }
            } catch (e) {
                console.error("Error computing subtree top files:", e);
            }
        }
    }

    renderTopFilesTable();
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
        const escapedPath = escapeHtml(f.path);
        const rankClass = idx === 0 ? "rank-1" : (idx === 1 ? "rank-2" : (idx === 2 ? "rank-3" : ""));
        const icon = getFileIcon(f.extension);
        const lastSep = Math.max(f.path.lastIndexOf("\\"), f.path.lastIndexOf("/"));
        const dirName = lastSep > 0 ? f.path.substring(0, lastSep) : f.path;

        return `
            <tr data-path="${escapedPath}" ondblclick="openExplorer(this.dataset.path)">
                <td style="text-align: center;"><span class="rank-badge ${rankClass}">${idx + 1}</span></td>
                <td>
                    <span style="margin-right: 6px;">${icon}</span>
                    <strong style="color: #f8fafc;">${escapeHtml(f.name)}</strong>
                </td>
                <td><span class="size-val" style="color: #38bdf8;">${f.sizeDisplay}</span></td>
                <td>
                    <span class="file-loc" data-path="${escapedPath}" title="Reveal in File Explorer: ${escapedPath}" onclick="openExplorer(this.dataset.path)">${escapeHtml(dirName)}</span>
                </td>
                <td>
                    <button class="btn-icon" data-path="${escapedPath}" title="Reveal in File Explorer" onclick="openExplorer(this.dataset.path)">📂 Reveal</button>
                    <button class="btn-icon" data-path="${escapedPath}" title="Launch File" onclick="openFile(this.dataset.path)">▶ Run</button>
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
