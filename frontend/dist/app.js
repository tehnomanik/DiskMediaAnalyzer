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
let mediaViewMode = "flat";
const expandedShows = new Set();
const expandedSeasons = new Set();

// Initialize on page load
window.addEventListener("DOMContentLoaded", () => {
    initAppVersion();
    initDefaultPath();
    initProgressEvents();
    setStatus(false, "Ready. Enter a folder or browse, then click 'Scan Disk' or 'Analyze Collection'.");
});

async function initAppVersion() {
    const backend = getBackend();
    if (!backend || !backend.GetAppVersion) return;
    try {
        const ver = await backend.GetAppVersion();
        const badge = document.getElementById("appVersionBadge");
        if (badge && ver) {
            badge.textContent = ver;
            badge.style.display = "inline-block";
        }
    } catch (e) {
        console.error("Error reading app version:", e);
    }
}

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
                    <strong style="color: ${e.isDir ? 'var(--text-primary)' : 'var(--text-size)'}">${escapeHtml(e.name)}</strong>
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
                <td style="color: var(--text-secondary)">${e.itemsDisplay}</td>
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
        expandedShows.clear();
        expandedSeasons.clear();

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

        // Search text (matches title, season, or fileName)
        if (query &&
            !m.title.toLowerCase().includes(query) &&
            !(m.season || "").toLowerCase().includes(query) &&
            !m.fileName.toLowerCase().includes(query)) {
            return false;
        }

        return true;
    });

    sortAndRenderMediaTable();
}

function onMediaViewModeChange() {
    const sel = document.getElementById("mediaViewMode");
    mediaViewMode = sel ? sel.value : "flat";
    updateExpandAllButton();
    sortAndRenderMediaTable();
}

function updateExpandAllButton() {
    const btn = document.getElementById("btnToggleExpandAll");
    if (!btn) return;
    if (mediaViewMode !== "grouped") {
        btn.style.display = "none";
        return;
    }
    btn.style.display = "inline-flex";
    const anyExpanded = expandedShows.size > 0 || expandedSeasons.size > 0;
    btn.textContent = anyExpanded ? "⊟ Collapse All" : "⊞ Expand All";
}

function toggleExpandAllShows() {
    if (expandedShows.size > 0 || expandedSeasons.size > 0) {
        expandedShows.clear();
        expandedSeasons.clear();
    } else {
        const { shows } = buildMediaGroups(currentMediaFiltered);
        shows.forEach(show => {
            expandedShows.add(show.showKey);
            show.seasons.forEach(season => {
                expandedSeasons.add(`${show.showKey}\x00${season.seasonKey}`);
            });
        });
    }
    updateExpandAllButton();
    sortAndRenderMediaTable();
}

function toggleShowGroup(showKey) {
    if (expandedShows.has(showKey)) {
        expandedShows.delete(showKey);
    } else {
        expandedShows.add(showKey);
    }
    updateExpandAllButton();
    sortAndRenderMediaTable();
}

function toggleSeasonGroup(showKey, seasonKey) {
    const seasonCompositeKey = `${showKey}\x00${seasonKey}`;
    if (expandedSeasons.has(seasonCompositeKey)) {
        expandedSeasons.delete(seasonCompositeKey);
    } else {
        expandedSeasons.add(seasonCompositeKey);
    }
    updateExpandAllButton();
    sortAndRenderMediaTable();
}

function extractEpisodeNumber(fileName) {
    if (!fileName) return Infinity;
    let m = fileName.match(/[sS]\d{1,2}[eE](\d{1,3})/);
    if (m) return parseInt(m[1], 10);
    m = fileName.match(/\b\d{1,2}x(\d{1,3})\b/i);
    if (m) return parseInt(m[1], 10);
    return Infinity;
}

function summarizeDistribution(countsMap) {
    const entries = Array.from(countsMap.entries()).sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]));
    if (entries.length === 0) return { label: "-", tooltip: "" };
    const top = entries[0][0];
    if (entries.length === 1) return { label: top, tooltip: top };
    const tooltip = entries.map(([k, v]) => `${k}: ${v}`).join(", ");
    return { label: `${top} (+${entries.length - 1})`, tooltip };
}

function formatGroupBadge(stats) {
    const total = stats.count;
    if (stats.x264Count > 0 && (stats.x265Count + stats.otherCount) > 0) {
        const parts = [`${stats.x264Count} x264`];
        if (stats.x265Count > 0) parts.push(`${stats.x265Count} x265`);
        if (stats.otherCount > 0) parts.push(`${stats.otherCount} other`);
        return { cls: "badge-mixed", text: `Mixed: ${parts.join(" / ")}` };
    }
    if (stats.x264Count === total && total > 0) {
        return { cls: "badge-x264", text: "x264" };
    }
    if (stats.x265Count === total && total > 0) {
        return { cls: "badge-x265", text: "x265" };
    }
    if (stats.x265Count > 0 && stats.otherCount > 0) {
        return { cls: "badge-x265", text: `x265 + ${stats.otherCount} other` };
    }
    const dom = summarizeDistribution(stats.codecs);
    return { cls: "badge-other", text: dom.label };
}

function formatGroupSummary(stats) {
    if (stats.x264Bytes > 0) {
        const savings = formatBytes(Math.round(stats.x264Bytes * 0.45));
        return `<span class="group-summary group-summary-savings">Est. savings: ~${savings}</span>`;
    }
    if (stats.x264Count === 0 && stats.x265Count > 0) {
        return `<span class="group-summary group-summary-done">All HEVC ✓</span>`;
    }
    return `<span class="group-summary">—</span>`;
}

function newGroupStats() {
    return {
        count: 0,
        totalSize: 0,
        x264Count: 0,
        x265Count: 0,
        otherCount: 0,
        x264Bytes: 0,
        codecs: new Map(),
        resolutions: new Map(),
        audios: new Map(),
    };
}

function addItemToStats(stats, m) {
    stats.count++;
    stats.totalSize += m.fileSize;
    if (m.isX264) {
        stats.x264Count++;
        stats.x264Bytes += m.fileSize;
    } else if (m.isX265) {
        stats.x265Count++;
    } else {
        stats.otherCount++;
    }
    const c = m.videoCodec || "Unknown";
    stats.codecs.set(c, (stats.codecs.get(c) || 0) + 1);
    const r = m.resolution || "Unknown";
    stats.resolutions.set(r, (stats.resolutions.get(r) || 0) + 1);
    const a = m.audioDisplay || "-";
    stats.audios.set(a, (stats.audios.get(a) || 0) + 1);
}

function buildMediaGroups(items) {
    const showMap = new Map();
    const movies = [];

    for (const m of items) {
        if (!m.season) {
            movies.push(m);
            continue;
        }

        const showKey = (m.showDir || m.title || "").trim().toLowerCase();
        let show = showMap.get(showKey);
        if (!show) {
            show = {
                type: "show",
                showKey,
                title: m.title,
                showDir: m.showDir || m.seasonDir || "",
                minFullPath: m.fullPath,
                stats: newGroupStats(),
                seasonMap: new Map(),
            };
            showMap.set(showKey, show);
        } else if (m.fullPath < show.minFullPath) {
            // Order-independent determinism: pick display title & showDir from lexicographically smallest fullPath.
            show.minFullPath = m.fullPath;
            show.title = m.title;
            show.showDir = m.showDir || m.seasonDir || show.showDir;
        }
        addItemToStats(show.stats, m);

        const seasonKey = m.season;
        let season = show.seasonMap.get(seasonKey);
        if (!season) {
            season = {
                seasonKey,
                seasonDir: m.seasonDir || m.showDir || "",
                minFullPath: m.fullPath,
                stats: newGroupStats(),
                episodes: [],
            };
            show.seasonMap.set(seasonKey, season);
        } else if (m.fullPath < season.minFullPath) {
            season.minFullPath = m.fullPath;
            season.seasonDir = m.seasonDir || season.seasonDir;
        }
        addItemToStats(season.stats, m);
        season.episodes.push(m);
    }

    const shows = Array.from(showMap.values()).map(show => {
        const seasons = Array.from(show.seasonMap.values()).sort((a, b) =>
            a.seasonKey.localeCompare(b.seasonKey, undefined, { numeric: true })
        );
        for (const s of seasons) {
            s.episodes.sort((a, b) => {
                const epA = extractEpisodeNumber(a.fileName);
                const epB = extractEpisodeNumber(b.fileName);
                if (epA !== epB) return epA - epB;
                return a.fileName.localeCompare(b.fileName, undefined, { numeric: true });
            });
            s.badge = formatGroupBadge(s.stats);
            s.res = summarizeDistribution(s.stats.resolutions);
            s.audio = summarizeDistribution(s.stats.audios);
        }
        show.seasons = seasons;
        show.badge = formatGroupBadge(show.stats);
        show.res = summarizeDistribution(show.stats.resolutions);
        show.audio = summarizeDistribution(show.stats.audios);
        return show;
    });

    return { shows, movies };
}

function renderMediaItemRow(m, extraClass = "") {
    const escapedPath = escapeHtml(m.fullPath);
    let badgeClass = "badge-other";
    if (m.isX264) badgeClass = "badge-x264";
    if (m.isX265) badgeClass = "badge-x265";
    const rowCls = [m.isX264 ? "row-x264" : "", extraClass].filter(Boolean).join(" ");

    return `
        <tr class="${rowCls}">
            <td><strong>${escapeHtml(m.title)}</strong></td>
            <td style="color: var(--text-secondary)">${escapeHtml(m.season || "-")}</td>
            <td><span class="badge ${badgeClass}">${escapeHtml(m.videoCodec)}</span></td>
            <td><span style="color: var(--text-size)">${escapeHtml(m.resolution)}</span></td>
            <td style="color: var(--text-secondary)">${escapeHtml(m.audioDisplay)}</td>
            <td><span class="size-val">${m.sizeDisplay}</span></td>
            <td style="color: var(--text-muted); font-size: 11px; max-width: 250px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;" title="${escapeHtml(m.fileName)}">${escapeHtml(m.fileName)}</td>
            <td>
                <button class="btn-icon" data-path="${escapedPath}" title="Show in File Explorer" onclick="openExplorer(this.dataset.path)">📂 Reveal</button>
                <button class="btn-icon" data-path="${escapedPath}" title="Play with Default Player" onclick="openFile(this.dataset.path)">▶ Play</button>
            </td>
        </tr>
    `;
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
    const tbody = document.getElementById("mediaTableBody");
    if (currentMediaFiltered.length === 0) {
        tbody.innerHTML = `<tr><td colspan="8" class="empty-state">No videos matching selected filters.</td></tr>`;
        return;
    }

    if (mediaViewMode === "grouped") {
        renderGroupedMediaTable(tbody);
        return;
    }

    currentMediaFiltered.sort((a, b) => {
        let valA = a[mediaSortCol];
        let valB = b[mediaSortCol];
        if (typeof valA === "string") {
            return mediaSortAsc ? valA.localeCompare(valB) : valB.localeCompare(valA);
        }
        return mediaSortAsc ? valA - valB : valB - valA;
    });

    tbody.innerHTML = currentMediaFiltered.map(m => renderMediaItemRow(m)).join("");
}

function renderGroupedMediaTable(tbody) {
    const { shows, movies } = buildMediaGroups(currentMediaFiltered);

    const topRows = [
        ...shows,
        ...movies.map(m => ({ type: "movie", item: m })),
    ];

    const getSortKey = (row) => {
        if (row.type === "movie") {
            const m = row.item;
            switch (mediaSortCol) {
                case "title": return m.title || "";
                case "season": return 0;
                case "videoCodec": return m.isX264 ? 1 : 0;
                case "resolution": return m.resolution || "";
                case "audioDisplay": return m.audioDisplay || "";
                default: return m.fileSize || 0;
            }
        }
        switch (mediaSortCol) {
            case "title": return row.title || "";
            case "season": return row.seasons.length;
            case "videoCodec": return row.stats.x264Count;
            case "resolution": return row.res.label || "";
            case "audioDisplay": return row.audio.label || "";
            default: return row.stats.totalSize;
        }
    };

    topRows.sort((a, b) => {
        const valA = getSortKey(a);
        const valB = getSortKey(b);
        let cmp = 0;
        if (typeof valA === "string" || typeof valB === "string") {
            cmp = String(valA).localeCompare(String(valB));
        } else {
            cmp = valA - valB;
        }
        if (cmp === 0) {
            const tA = a.type === "movie" ? a.item.title : a.title;
            const tB = b.type === "movie" ? b.item.title : b.title;
            cmp = (tA || "").localeCompare(tB || "");
        }
        return mediaSortAsc ? cmp : -cmp;
    });

    const htmlParts = [];
    for (const row of topRows) {
        if (row.type === "movie") {
            htmlParts.push(renderMediaItemRow(row.item));
            continue;
        }

        const isShowExpanded = expandedShows.has(row.showKey);
        const chevron = isShowExpanded ? "▼" : "▶";
        const seasonLabel = row.seasons.length === 1 ? "1 season" : `${row.seasons.length} seasons`;
        const epLabel = row.stats.count === 1 ? "1 ep" : `${row.stats.count} eps`;
        const showCls = row.stats.x264Count > 0 ? "row-group-show row-group-has-x264" : "row-group-show";

        htmlParts.push(`
            <tr class="${showCls}" data-show-key="${escapeHtml(row.showKey)}" onclick="toggleShowGroup(this.dataset.showKey)">
                <td>
                    <span class="group-chevron">${chevron}</span>
                    <span style="margin-right: 5px;">📺</span>
                    <strong>${escapeHtml(row.title)}</strong>
                    <span class="group-meta">${epLabel}</span>
                </td>
                <td style="color: var(--text-secondary)">${seasonLabel}</td>
                <td><span class="badge ${row.badge.cls}">${escapeHtml(row.badge.text)}</span></td>
                <td><span style="color: var(--text-size)" title="${escapeHtml(row.res.tooltip)}">${escapeHtml(row.res.label)}</span></td>
                <td style="color: var(--text-secondary)" title="${escapeHtml(row.audio.tooltip)}">${escapeHtml(row.audio.label)}</td>
                <td><span class="size-val">${formatBytes(row.stats.totalSize)}</span></td>
                <td>${formatGroupSummary(row.stats)}</td>
                <td>
                    <button class="btn-icon" data-path="${escapeHtml(row.showDir)}" title="Open Show Folder" onclick="event.stopPropagation(); openExplorer(this.dataset.path)">📂 Reveal</button>
                </td>
            </tr>
        `);

        if (!isShowExpanded) continue;

        for (const season of row.seasons) {
            const compKey = `${row.showKey}\x00${season.seasonKey}`;
            const isSeasonExpanded = expandedSeasons.has(compKey);
            const sChevron = isSeasonExpanded ? "▼" : "▶";
            const sEpLabel = season.stats.count === 1 ? "1 ep" : `${season.stats.count} eps`;

            htmlParts.push(`
                <tr class="row-group-season" data-show-key="${escapeHtml(row.showKey)}" data-season-key="${escapeHtml(season.seasonKey)}" onclick="toggleSeasonGroup(this.dataset.showKey, this.dataset.seasonKey)">
                    <td>
                        <span class="group-chevron">${sChevron}</span>
                        <span style="margin-right: 5px;">📁</span>
                        <strong>${escapeHtml(season.seasonKey)}</strong>
                    </td>
                    <td style="color: var(--text-secondary)">${sEpLabel}</td>
                    <td><span class="badge ${season.badge.cls}">${escapeHtml(season.badge.text)}</span></td>
                    <td><span style="color: var(--text-size)" title="${escapeHtml(season.res.tooltip)}">${escapeHtml(season.res.label)}</span></td>
                    <td style="color: var(--text-secondary)" title="${escapeHtml(season.audio.tooltip)}">${escapeHtml(season.audio.label)}</td>
                    <td><span class="size-val">${formatBytes(season.stats.totalSize)}</span></td>
                    <td>${formatGroupSummary(season.stats)}</td>
                    <td>
                        <button class="btn-icon" data-path="${escapeHtml(season.seasonDir)}" title="Open Season Folder" onclick="event.stopPropagation(); openExplorer(this.dataset.path)">📂 Reveal</button>
                    </td>
                </tr>
            `);

            if (!isSeasonExpanded) continue;

            for (const ep of season.episodes) {
                htmlParts.push(renderMediaItemRow(ep, "row-group-episode"));
            }
        }
    }

    tbody.innerHTML = htmlParts.join("");
    updateExpandAllButton();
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
                    <strong style="color: var(--text-primary);">${escapeHtml(f.name)}</strong>
                </td>
                <td><span class="size-val">${f.sizeDisplay}</span></td>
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
