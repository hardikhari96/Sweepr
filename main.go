// sweepr - a small, safe disk-cache cleaner for Windows with a web UI.
//
// Run with no arguments to open the UI in your browser. It lists each
// application's cache size and gives you Clean buttons (per-app and Clean All).
// Only well-known, auto-regenerating cache/temp locations are touched; locked
// files in use are skipped, and a guard refuses to touch root/short paths.
//
//   sweepr.exe              open the UI in the browser
//   sweepr.exe -clean       headless: clean all safe groups and exit (for Task Scheduler)
//   sweepr.exe -aggressive  include big re-download caches (Playwright, Claude VM, Chrome AI model)
//
// Build (Go required):  go build -ldflags "-H windowsgui" -o sweepr.exe
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Target is one filesystem location to clean.
type Target struct {
	Path string
	Mode string // "contents" = empty dir but keep it; "tree" = delete dir entirely
}

// Group is an application's collection of cache locations, shown as one UI row.
type Group struct {
	Name     string
	Targets  []Target
	Special  string // "recyclebin" / "docker" use APIs/commands instead of file paths
	Note     string // shown in the UI (e.g. re-download warning)
	ReadOnly bool   // scan-only: show size, no Clean button, excluded from "Clean All"
}

var aggressiveFlag bool

func main() {
	clean := flag.Bool("clean", false, "headless: clean all safe groups and exit (for scheduled task)")
	agg := flag.Bool("aggressive", false, "include large re-download caches (Playwright, Claude VM, Chrome AI model)")
	flag.Parse()
	aggressiveFlag = *agg

	if *clean {
		runHeadless()
		return
	}
	runUI()
}

// ---------- cleanup target definitions ----------

func buildGroups(aggressive bool) []Group {
	local := os.Getenv("LOCALAPPDATA")
	roaming := os.Getenv("APPDATA")
	home := userHome()
	progData := os.Getenv("ProgramData")
	winDir := os.Getenv("windir")

	var gs []Group
	t := func(p, mode string) Target { return Target{Path: p, Mode: mode} }
	add := func(name, note, special string, ts ...Target) {
		var valid []Target
		for _, x := range ts {
			if x.Path != "" {
				valid = append(valid, x)
			}
		}
		gs = append(gs, Group{Name: name, Note: note, Special: special, Targets: valid})
	}

	add("Windows / Temp", "", "",
		t(filepath.Join(local, "Temp"), "contents"),
		t(filepath.Join(winDir, "Temp"), "contents"))
	add("npm", "", "", t(filepath.Join(local, "npm-cache"), "contents"))
	add("Yarn", "", "", t(filepath.Join(local, "Yarn", "Cache"), "contents"))
	add("pip", "", "", t(filepath.Join(local, "pip", "cache"), "contents"))
	add("Gradle", "", "", t(filepath.Join(home, ".gradle", "caches"), "contents"))
	add("NVIDIA", "", "",
		t(filepath.Join(progData, "NVIDIA Corporation", "Downloader"), "contents"),
		t(filepath.Join(progData, "NVIDIA Corporation", "NV_Cache"), "contents"))

	var vscode []Target
	for _, c := range []string{"Cache", "CachedData", "Code Cache", "GPUCache"} {
		vscode = append(vscode, t(filepath.Join(roaming, "Code", c), "tree"))
	}
	add("VS Code", "", "", vscode...)

	var chrome []Target
	chromeUD := filepath.Join(local, "Google", "Chrome", "User Data")
	if entries, err := os.ReadDir(chromeUD); err == nil {
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() && (n == "Default" || n == "Guest Profile" || n == "System Profile" || strings.HasPrefix(n, "Profile")) {
				for _, c := range []string{"Cache", "Code Cache", "GPUCache", "GrShaderCache", "DawnGraphiteCache", "DawnWebGPUCache"} {
					chrome = append(chrome, t(filepath.Join(chromeUD, n, c), "tree"))
				}
			}
		}
	}
	if len(chrome) > 0 {
		add("Google Chrome", "all profiles", "", chrome...)
	}

	var ff []Target
	ffP := filepath.Join(local, "Mozilla", "Firefox", "Profiles")
	if entries, err := os.ReadDir(ffP); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				ff = append(ff, t(filepath.Join(ffP, e.Name(), "cache2"), "tree"))
			}
		}
	}
	if len(ff) > 0 {
		add("Firefox", "disk cache; profiles kept", "", ff...)
	}

	add("Recycle Bin", "", "recyclebin")

	// Android SDK: scan-only. Re-downloadable, but auto-deleting would break
	// builds, so we only show the size and never clean it automatically.
	sdk := filepath.Join(local, "Android", "Sdk")
	if _, err := os.Stat(sdk); err == nil {
		add("Android SDK", "re-downloadable; cleaned manually only", "",
			t(filepath.Join(sdk, "system-images"), "tree"),
			t(filepath.Join(sdk, "ndk"), "tree"),
			t(filepath.Join(sdk, "ndk-bundle"), "tree"))
		gs[len(gs)-1].ReadOnly = true
	}

	// Docker: prunes only unused/dangling data, and only when the daemon is
	// running. Shown only if the docker CLI is installed.
	if _, err := exec.LookPath("docker"); err == nil {
		add("Docker (unused)", "prunes dangling/stopped data when Docker is running", "docker")
	}

	if aggressive {
		add("Playwright", "re-downloads via 'playwright install'", "",
			t(filepath.Join(local, "ms-playwright"), "tree"))
		add("Claude (VM bundle)", "~12 GB; re-downloads on next use", "",
			t(filepath.Join(local, "Packages", "Claude_pzs8sxrjxfjjc", "LocalCache", "Roaming", "Claude", "vm_bundles"), "tree"))
		add("Chrome AI model", "~4 GB on-device model; re-downloads when needed", "",
			t(filepath.Join(chromeUD, "OptGuideOnDeviceModel"), "tree"))
	}
	return gs
}

// ---------- sizing & cleaning ----------

func groupSize(g Group) int64 {
	switch g.Special {
	case "recyclebin":
		return recycleBinSize()
	case "docker":
		return -1 // unknown until pruned
	}
	var total int64
	for _, t := range g.Targets {
		total += dirSize(t.Path)
	}
	return total
}

func cleanGroup(g Group) int64 {
	if g.ReadOnly {
		return 0
	}
	switch g.Special {
	case "recyclebin":
		before := recycleBinSize()
		emptyRecycleBin()
		return before
	case "docker":
		return dockerPrune()
	}
	var freed int64
	for _, t := range g.Targets {
		if !isSafePath(t.Path) {
			continue
		}
		if _, err := os.Stat(t.Path); err != nil {
			continue
		}
		before := dirSize(t.Path)
		if t.Mode == "tree" {
			os.RemoveAll(t.Path)
		} else {
			clearContents(t.Path)
		}
		if d := before - dirSize(t.Path); d > 0 {
			freed += d
		}
	}
	return freed
}

func clearContents(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		os.RemoveAll(filepath.Join(dir, e.Name()))
	}
}

func dirSize(path string) int64 {
	var total int64
	filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, e := d.Info(); e == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func isSafePath(p string) bool {
	c := filepath.Clean(strings.TrimSpace(p))
	if len(c) < 8 {
		return false
	}
	vol := filepath.VolumeName(c)
	return c != vol && c != vol+`\`
}

// ---------- Docker (prune unused, only if running) ----------

func dockerPrune() int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "docker", "info").Run() != nil {
		return 0 // daemon not running / not reachable
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel2()
	out, _ := exec.CommandContext(ctx2, "docker", "system", "prune", "-f").CombinedOutput()
	return parseReclaimed(string(out))
}

func parseReclaimed(out string) int64 {
	const marker = "Total reclaimed space:"
	i := strings.LastIndex(out, marker)
	if i < 0 {
		return 0
	}
	fields := strings.Fields(out[i+len(marker):])
	if len(fields) == 0 {
		return 0
	}
	return parseHuman(fields[0])
}

// parseHuman converts a size like "721MB" or "1.2GiB" into bytes.
func parseHuman(s string) int64 {
	s = strings.TrimSpace(s)
	j := 0
	for j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == '.') {
		j++
	}
	num, _ := strconv.ParseFloat(s[:j], 64)
	unit := strings.ToLower(strings.TrimSpace(s[j:]))
	mult := map[string]float64{
		"": 1, "b": 1,
		"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
		"kib": 1024, "mib": 1048576, "gib": 1073741824, "tib": 1099511627776,
	}
	m, ok := mult[unit]
	if !ok {
		m = 1
	}
	return int64(num * m)
}

// ---------- headless mode (scheduled task) ----------

func runHeadless() {
	before := int64(freeSpace(userHome()))
	for _, g := range buildGroups(aggressiveFlag) {
		if g.ReadOnly {
			continue
		}
		if f := cleanGroup(g); f > 0 {
			fmt.Printf("  %-22s freed %s\n", g.Name, humanBytes(f))
		}
	}
	after := int64(freeSpace(userHome()))
	fmt.Printf("Reclaimed: %s | Free now: %s\n", humanBytes(after-before), humanBytes(after))
}

// ---------- web UI ----------

func runUI() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("Could not start UI:", err)
		return
	}
	url := "http://" + ln.Addr().String()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(indexHTML))
	})
	mux.HandleFunc("/api/scan", handleScan)
	mux.HandleFunc("/api/clean", handleClean)

	fmt.Println("sweepr UI is running at", url)
	fmt.Println("Close this window to stop it.")
	openBrowser(url)
	http.Serve(ln, mux)
}

type scanRow struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Human    string `json:"human"`
	Note     string `json:"note"`
	Special  bool   `json:"special"`
	ReadOnly bool   `json:"readonly"`
}

func handleScan(w http.ResponseWriter, r *http.Request) {
	groups := buildGroups(r.URL.Query().Get("aggressive") == "1")
	rows := make([]scanRow, len(groups))
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Add(1)
		go func(i int, g Group) {
			defer wg.Done()
			s := groupSize(g)
			h := ""
			if s >= 0 {
				h = humanBytes(s)
			}
			rows[i] = scanRow{g.Name, s, h, g.Note, g.Special != "", g.ReadOnly}
		}(i, g)
	}
	wg.Wait()
	writeJSON(w, map[string]any{"rows": rows, "free": humanBytes(int64(freeSpace(userHome())))})
}

func handleClean(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	groups := buildGroups(r.URL.Query().Get("aggressive") == "1")
	var freed int64
	for _, g := range groups {
		if name == "ALL" {
			if g.ReadOnly {
				continue
			}
			freed += cleanGroup(g)
		} else if g.Name == name {
			freed += cleanGroup(g)
		}
	}
	writeJSON(w, map[string]any{"freed": freed, "human": humanBytes(freed), "free": humanBytes(int64(freeSpace(userHome())))})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func openBrowser(url string) {
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

// ---------- Windows shell / disk helpers ----------

func freeSpace(path string) uint64 {
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	var freeAvail uint64
	proc.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&freeAvail)), 0, 0)
	return freeAvail
}

func emptyRecycleBin() bool {
	const flags = 0x1 | 0x2 | 0x4 // no confirm, no progress, no sound
	proc := syscall.NewLazyDLL("shell32.dll").NewProc("SHEmptyRecycleBinW")
	ret, _, _ := proc.Call(0, 0, uintptr(flags))
	return ret == 0
}

func recycleBinSize() int64 {
	type rbInfo struct {
		cbSize      uint32
		_           uint32 // alignment padding ahead of the int64 fields
		i64Size     int64
		i64NumItems int64
	}
	var info rbInfo
	info.cbSize = uint32(unsafe.Sizeof(info))
	proc := syscall.NewLazyDLL("shell32.dll").NewProc("SHQueryRecycleBinW")
	ret, _, _ := proc.Call(0, uintptr(unsafe.Pointer(&info)))
	if ret != 0 || info.i64Size < 0 {
		return 0
	}
	return info.i64Size
}

func userHome() string {
	if h := os.Getenv("USERPROFILE"); h != "" {
		return h
	}
	return `C:\`
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// ---------- embedded UI ----------

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>sweepr</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin:0; font-family:'Segoe UI', system-ui, sans-serif; background:#0f1115; color:#e7e9ee; }
  .wrap { max-width:760px; margin:0 auto; padding:28px 20px 60px; }
  header { display:flex; align-items:baseline; justify-content:space-between; flex-wrap:wrap; gap:8px; }
  h1 { font-size:22px; margin:0; font-weight:650; }
  h1 span { color:#7c9cff; }
  .free { font-size:13px; color:#9aa3b2; }
  .free b { color:#e7e9ee; }
  .bar { display:flex; align-items:center; gap:12px; margin:18px 0; flex-wrap:wrap; }
  .total { font-size:14px; color:#9aa3b2; }
  .total b { color:#5ed28a; font-size:16px; }
  label.agg { font-size:13px; color:#9aa3b2; display:flex; align-items:center; gap:6px; cursor:pointer; }
  button { font:inherit; border:0; border-radius:8px; padding:8px 14px; cursor:pointer; transition:.15s; }
  button:disabled { opacity:.5; cursor:default; }
  .primary { background:#7c9cff; color:#0b0d12; font-weight:600; }
  .primary:hover:not(:disabled) { background:#94b0ff; }
  .ghost { background:#1b1f29; color:#cdd3df; }
  .ghost:hover:not(:disabled) { background:#262c39; }
  .clean { background:#243246; color:#bcd0ff; padding:6px 12px; font-size:13px; }
  .clean:hover:not(:disabled) { background:#30435e; }
  table { width:100%; border-collapse:collapse; margin-top:6px; }
  th { text-align:left; font-size:12px; text-transform:uppercase; letter-spacing:.04em; color:#727a89; padding:10px 8px; border-bottom:1px solid #20242f; }
  td { padding:12px 8px; border-bottom:1px solid #181c25; vertical-align:middle; }
  tr:hover td { background:#13161d; }
  .app { font-weight:550; }
  .note { display:block; font-size:11px; color:#727a89; font-weight:400; margin-top:2px; }
  .size { font-variant-numeric:tabular-nums; color:#cdd3df; }
  .size.zero { color:#4b5160; }
  .right { text-align:right; }
  .toast { position:fixed; left:50%; bottom:26px; transform:translateX(-50%); background:#16321f; color:#9be7b4; border:1px solid #295a38; padding:10px 18px; border-radius:10px; font-size:14px; opacity:0; transition:.25s; pointer-events:none; }
  .toast.show { opacity:1; }
  .muted { color:#727a89; font-size:13px; }
  .spin { display:inline-block; width:13px; height:13px; border:2px solid #3a4150; border-top-color:#7c9cff; border-radius:50%; animation:s .7s linear infinite; vertical-align:-2px; }
  @keyframes s { to { transform:rotate(360deg); } }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <h1>Sweep<span>r</span></h1>
    <div class="free">Free on C: <b id="free">&mdash;</b></div>
  </header>

  <div class="bar">
    <button class="primary" id="cleanAll">Clean All</button>
    <button class="ghost" id="rescan">Rescan</button>
    <label class="agg"><input type="checkbox" id="aggressive"> include big re-downloads (Playwright, Claude VM, Chrome AI)</label>
    <span class="total" style="margin-left:auto">Reclaimable: <b id="total">&mdash;</b></span>
  </div>

  <table>
    <thead><tr><th>Application</th><th class="right">Cache size</th><th class="right">Action</th></tr></thead>
    <tbody id="rows"><tr><td colspan="3" class="muted">Scanning&hellip; <span class="spin"></span></td></tr></tbody>
  </table>
</div>
<div class="toast" id="toast"></div>

<script>
var rowsEl = document.getElementById('rows');
var toastEl = document.getElementById('toast');

function agg(){ return document.getElementById('aggressive').checked ? '1' : '0'; }
function toast(msg){ toastEl.textContent = msg; toastEl.classList.add('show'); setTimeout(function(){ toastEl.classList.remove('show'); }, 2600); }
function esc(s){ return String(s).replace(/[&<>"]/g, function(c){ return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]; }); }

function humanFromBytes(b){
  var u = ['B','KB','MB','GB','TB']; var i = 0; var n = b;
  while (n >= 1024 && i < u.length-1){ n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(2)) + ' ' + u[i];
}

function scan(){
  rowsEl.innerHTML = '<tr><td colspan="3" class="muted">Scanning&hellip; <span class="spin"></span></td></tr>';
  fetch('/api/scan?aggressive=' + agg()).then(function(r){ return r.json(); }).then(function(d){
    document.getElementById('free').textContent = d.free;
    var total = 0, html = '';
    d.rows.forEach(function(row){
      if (row.size > 0 && !row.readonly){ total += row.size; }
      var sizeText = row.size < 0 ? '&mdash;' : esc(row.human);
      var zero = row.size === 0 ? ' zero' : '';
      var note = row.note ? '<span class="note">' + esc(row.note) + '</span>' : '';
      var action;
      if (row.readonly){
        action = '<button class="clean" disabled title="cleaned manually only">manual</button>';
      } else if (row.special || row.size > 0){
        action = '<button class="clean" data-name="' + esc(row.name) + '">Clean</button>';
      } else {
        action = '<button class="clean" disabled>Empty</button>';
      }
      html += '<tr><td class="app">' + esc(row.name) + note + '</td>'
            + '<td class="right size' + zero + '">' + sizeText + '</td>'
            + '<td class="right">' + action + '</td></tr>';
    });
    rowsEl.innerHTML = html;
    document.getElementById('total').textContent = humanFromBytes(total);
  });
}

function cleanOne(name, btn){
  if (btn){ btn.disabled = true; btn.innerHTML = '<span class="spin"></span>'; }
  fetch('/api/clean?name=' + encodeURIComponent(name) + '&aggressive=' + agg(), { method:'POST' })
    .then(function(r){ return r.json(); })
    .then(function(d){
      toast((name === 'ALL' ? 'Cleaned everything' : 'Cleaned ' + name) + ' — freed ' + d.human);
      scan();
    });
}

rowsEl.addEventListener('click', function(e){
  var b = e.target.closest('button[data-name]');
  if (b){ cleanOne(b.getAttribute('data-name'), b); }
});
document.getElementById('cleanAll').addEventListener('click', function(){ cleanOne('ALL', null); });
document.getElementById('rescan').addEventListener('click', scan);
document.getElementById('aggressive').addEventListener('change', scan);
scan();
</script>
</body>
</html>`
