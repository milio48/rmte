package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	githubRepo      = "milio48/rmte"
	githubLatestURL = "https://api.github.com/repos/" + githubRepo + "/releases/latest"
)

type githubRelease struct {
	TagName string        `json:"tag_name"`
	Name    string        `json:"name"`
	Body    string        `json:"body"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

func parseChecksumForAsset(checksumContent, targetAssetName string) string {
	scanner := bufio.NewScanner(strings.NewReader(checksumContent))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			hashVal := strings.ToLower(strings.TrimSpace(fields[0]))
			fileName := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
			if fileName == targetAssetName {
				return hashVal
			}
		}
	}
	return ""
}

func cmdUpdate() {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "Check for updates without downloading")
	c := fs.Bool("c", false, "Alias for --check")
	force := fs.Bool("force", false, "Force re-download even if already on the latest version")
	restart := fs.Bool("restart", false, "Gracefully restart running background session after update")
	r := fs.Bool("r", false, "Alias for --restart")
	skipChecksum := fs.Bool("skip-checksum-verify", false, "Skip SHA-256 checksum verification against release checksums.txt")
	noChecksum := fs.Bool("no-checksum", false, "Alias for --skip-checksum-verify")

	if len(os.Args) > 1 {
		_ = fs.Parse(os.Args[1:])
	}

	exePath, err := os.Executable()
	if err != nil {
		fatalf("Error determining executable path: %v", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		fatalf("Error resolving symlink: %v", err)
	}

	if isNpmInstallPath(exePath) {
		fmt.Println("rmte was installed via npm. Update with:")
		fmt.Println("  npm update -g @milio48/rmte")
		return
	}

	fmt.Printf("Current version: v%s (%s/%s)\n", appVersion, runtime.GOOS, runtime.GOARCH)
	fmt.Printf("Checking for updates from https://github.com/%s ...\n", githubRepo)

	release, err := fetchLatestRelease()
	if err != nil {
		fatalf("Error checking for updates: %v", err)
	}

	latestVersion := strings.TrimPrefix(release.TagName, "v")
	cmp := compareVersions(appVersion, latestVersion)

	if cmp >= 0 && !*force {
		fmt.Printf("✅ rmte is already up to date (version v%s).\n", appVersion)
		return
	}

	fmt.Printf("✨ New version available: v%s -> v%s\n", appVersion, latestVersion)

	if *checkOnly || *c {
		fmt.Printf("Run 'rmte update' to download and install this update.\n")
		return
	}

	// Determine matching asset
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	targetAssetName := fmt.Sprintf("rmte-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext)

	var targetAsset *githubAsset
	for i := range release.Assets {
		if release.Assets[i].Name == targetAssetName {
			targetAsset = &release.Assets[i]
			break
		}
	}

	if targetAsset == nil {
		fatalf("Error: No release binary found for %s/%s in release %s", runtime.GOOS, runtime.GOARCH, release.TagName)
	}

	fmt.Printf("Downloading %s (%.2f MB)...\n", targetAsset.Name, float64(targetAsset.Size)/(1024*1024))

	exeDir := filepath.Dir(exePath)
	tempFile, err := os.CreateTemp(exeDir, "rmte-update-*.tmp")
	if err != nil {
		fatalf("Error creating temporary update file in %s: %v", exeDir, err)
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)

	if err := downloadAsset(targetAsset.BrowserDownloadURL, tempFile); err != nil {
		_ = tempFile.Close()
		fatalf("Error downloading update: %v", err)
	}
	_ = tempFile.Close()

	if !(*skipChecksum || *noChecksum) {
		var checksumAsset *githubAsset
		for i := range release.Assets {
			if release.Assets[i].Name == "checksums.txt" {
				checksumAsset = &release.Assets[i]
				break
			}
		}
		if checksumAsset == nil {
			fatalf("Error: checksums.txt not found in release %s. Update aborted for safety (re-run with --skip-checksum-verify to override)", release.TagName)
		}

		var checksumBuf bytes.Buffer
		if err := downloadAsset(checksumAsset.BrowserDownloadURL, &checksumBuf); err != nil {
			fatalf("Error downloading checksums.txt: %v", err)
		}

		expectedHash := parseChecksumForAsset(checksumBuf.String(), targetAssetName)
		if expectedHash == "" {
			fatalf("Error: asset %q not listed in checksums.txt for release %s. Update aborted.", targetAssetName, release.TagName)
		}

		f, err := os.Open(tempPath)
		if err != nil {
			fatalf("Error reading downloaded update for verification: %v", err)
		}
		hasher := sha256.New()
		if _, err := io.Copy(hasher, f); err != nil {
			_ = f.Close()
			fatalf("Error calculating checksum of downloaded update: %v", err)
		}
		_ = f.Close()

		calcHash := hex.EncodeToString(hasher.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(calcHash)), []byte(strings.ToLower(expectedHash))) != 1 {
			fatalf("FATAL: Checksum mismatch for %s!\n  Expected: %s\n  Actual:   %s\nUpdate aborted for safety.", targetAssetName, expectedHash, calcHash)
		}
		fmt.Printf("✅ Checksum verified (SHA-256: %s)\n", calcHash)
	} else {
		fmt.Println("⚠️  Skipping checksum verification (--skip-checksum-verify)")
	}

	if err := os.Chmod(tempPath, 0755); err != nil {
		fatalf("Error setting executable permissions: %v", err)
	}

	// Replace the current executable
	if err := replaceExecutable(tempPath, exePath); err != nil {
		fatalf("Error applying update: %v", err)
	}

	fmt.Printf("✅ Successfully updated rmte to v%s!\n", latestVersion)

	// If restart requested, restart running background session
	if *restart || *r {
		restartActiveSession(exePath)
	}
}

func isNpmInstallPath(exePath string) bool {
	return hasNpmPackagePathSegments(exePath, os.PathSeparator, runtime.GOOS == "windows")
}

func hasNpmPackagePathSegments(exePath string, sep rune, caseInsensitive bool) bool {
	if exePath == "" {
		return false
	}
	eqSeg := func(a, b string) bool {
		if caseInsensitive {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	parts := strings.Split(exePath, string(sep))
	for i := 0; i < len(parts); i++ {
		if !eqSeg(parts[i], "node_modules") {
			continue
		}
		if i+3 < len(parts) && eqSeg(parts[i+1], "@milio48") && eqSeg(parts[i+2], "rmte") && parts[i+3] != "" {
			return true
		}
		if i+2 < len(parts) && eqSeg(parts[i+1], "rmte") && parts[i+2] != "" {
			return true
		}
	}
	return false
}

func fetchLatestRelease() (*githubRelease, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", githubLatestURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", fmt.Sprintf("rmte/%s", appVersion))
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned status %s", resp.Status)
	}

	var rel githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

func downloadAsset(url string, w io.Writer) error {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", fmt.Sprintf("rmte/%s", appVersion))

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download server returned %s", resp.Status)
	}

	_, err = io.Copy(w, resp.Body)
	return err
}

func replaceExecutable(newBinaryPath, currentExePath string) error {
	if runtime.GOOS == "windows" {
		oldExePath := currentExePath + ".old"
		_ = os.Remove(oldExePath) // remove previous old file if present
		if err := os.Rename(currentExePath, oldExePath); err != nil {
			return fmt.Errorf("failed to backup current executable: %w", err)
		}
		if err := os.Rename(newBinaryPath, currentExePath); err != nil {
			// Rollback if possible
			_ = os.Rename(oldExePath, currentExePath)
			return fmt.Errorf("failed to place new executable: %w", err)
		}
		_ = os.Remove(oldExePath) // best effort delete
		return nil
	}

	// On Unix, atomic rename is supported
	return os.Rename(newBinaryPath, currentExePath)
}

// cleanOldBinary removes leftover .old binaries from previous updates (Windows)
func cleanOldBinary() {
	if runtime.GOOS != "windows" {
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	oldPath := exePath + ".old"
	if _, err := os.Stat(oldPath); err == nil {
		_ = os.Remove(oldPath)
	}
}

type restartTarget struct {
	sessionID string
	pidFile   string
	pid       int
	meta      *SessionMeta
}

// findRunningRMTEPids scans /proc on Linux for any other running rmte processes matching this binary or cwd (PID != current)
func findRunningRMTEPids(exePath string) []int {
	if runtime.GOOS != "linux" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	currentPid := os.Getpid()
	currentCwd, _ := os.Getwd()
	cleanExe, _ := filepath.EvalSymlinks(exePath)
	if cleanExe == "" {
		cleanExe = exePath
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == currentPid {
			continue
		}

		matched := false
		// 1. Verify executable path via /proc/<pid>/exe
		if targetExe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
			targetExeClean, _ := filepath.EvalSymlinks(targetExe)
			if targetExeClean == cleanExe || filepath.Base(targetExe) == filepath.Base(exePath) {
				matched = true
			}
		}

		// 2. Fallback to /proc/<pid>/comm if exe link was inaccessible
		if !matched {
			if commBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid)); err == nil {
				if strings.TrimSpace(string(commBytes)) == "rmte" {
					matched = true
				}
			}
		}

		if matched {
			// Ensure working directory matches so we don't kill other containers/users
			if targetCwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil && currentCwd != "" {
				if targetCwd != currentCwd {
					continue
				}
			}
			pids = append(pids, pid)
		}
	}
	return pids
}

// restartActiveSession searches for active sessions and relaunches them with new binary
func restartActiveSession(exePath string) {
	targets := make(map[string]*restartTarget)

	// 1. Scan PID files
	if matches, err := filepath.Glob("rmte-*.pid"); err == nil {
		for _, pf := range matches {
			data, err := os.ReadFile(pf)
			if err != nil {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 || pid == os.Getpid() {
				continue
			}
			sID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(pf), "rmte-"), ".pid")
			if isPidRMTE(pid, exePath) {
				targets[sID] = &restartTarget{
					sessionID: sID,
					pidFile:   pf,
					pid:       pid,
				}
			} else {
				_ = os.Remove(pf)
			}
		}
	}

	// 2. Scan meta files to attach metadata or detect sessions
	if matches, err := filepath.Glob("rmte-*.meta"); err == nil {
		for _, mf := range matches {
			sID := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(mf), "rmte-"), ".meta")
			meta, err := loadSessionMeta(sID)
			if err != nil || meta == nil {
				continue
			}
			if target, exists := targets[sID]; exists {
				target.meta = meta
			}
		}
	}

	// 3. Fallback: if no PID file found, check for running rmte process on Linux matching exe/cwd
	if len(targets) == 0 {
		runningPids := findRunningRMTEPids(exePath)
		if len(runningPids) > 0 {
			var foundSessionID string
			var foundMeta *SessionMeta
			if matches, err := filepath.Glob("rmte-*.meta"); err == nil && len(matches) > 0 {
				foundSessionID = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(matches[0]), "rmte-"), ".meta")
				foundMeta, _ = loadSessionMeta(foundSessionID)
			}
			for _, p := range runningPids {
				sID := foundSessionID
				if sID == "" {
					sID = fmt.Sprintf("proc-%d", p)
				}
				targets[sID] = &restartTarget{
					sessionID: sID,
					pid:       p,
					meta:      foundMeta,
				}
			}
		}
	}

	if len(targets) == 0 {
		fmt.Println("No active background session PID files found to restart.")
		return
	}

	for sessionID, target := range targets {
		fmt.Printf("Stopping previous session %q (PID %d)...\n", sessionID, target.pid)
		_ = killPid(target.pid)
		if target.pidFile != "" {
			_ = os.Remove(target.pidFile)
		}

		// Wait for process to fully terminate (up to 5 seconds)
		killDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(killDeadline) && isPidAlive(target.pid) {
			time.Sleep(100 * time.Millisecond)
		}

		meta := target.meta

		// Check if a supervisor (e.g. startup.sh loop, systemd, docker) restarts it automatically
		restartedBySupervisor := false
		if meta != nil && meta.Port > 0 {
			pollDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(pollDeadline) {
				conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", meta.Port), 200*time.Millisecond)
				if err == nil {
					conn.Close()
					restartedBySupervisor = true
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}

		if restartedBySupervisor {
			fmt.Printf("✅ Session %q restarted by supervisor. Connected web viewers will auto-reconnect!\n", sessionID)
			continue
		}

		// Relaunch if not supervised
		if sessionID != "relay" && meta == nil {
			fmt.Printf("Session %q (PID %d) stopped cleanly. Awaiting supervisor restart.\n", sessionID, target.pid)
			continue
		}

		args := buildRestartArgs(sessionID, meta)
		if len(args) == 0 {
			continue
		}

		if sessionID == "relay" {
			fmt.Printf("Restoring relay session with new binary...\n")
		} else if meta.Mode == modeStandalone || meta.Mode == modeHybrid {
			fmt.Printf("Restoring %s serve session %q with original encrypted credentials & configuration...\n", meta.Mode, sessionID)
		} else {
			fmt.Printf("Restoring share session %q with original encrypted credentials & configuration...\n", sessionID)
		}

		cmd := exec.Command(exePath, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Printf("Warning: failed to restart session %q: %v\n", sessionID, err)
		} else {
			fmt.Printf("✅ Session %q restarted. Connected web viewers will auto-reconnect!\n", sessionID)
		}
	}
}

// buildRestartArgs constructs the command-line arguments to relaunch a session
func buildRestartArgs(sessionID string, meta *SessionMeta) []string {
	if sessionID == "relay" || (meta != nil && meta.Mode == modeRelay) {
		args := []string{"serve", "--mode=relay", "-q"}
		if meta != nil {
			if meta.SessionID != "" && meta.SessionID != "relay" {
				args = append(args, "--id="+meta.SessionID)
			}
			if meta.Port > 0 {
				args = append(args, fmt.Sprintf("--port=%d", meta.Port))
			}
			if meta.Public {
				args = append(args, "--public")
			}
			if meta.PublicURL != "" {
				args = append(args, "--public-url="+meta.PublicURL)
			}
			if meta.WebPath != "" {
				args = append(args, "--web-path="+meta.WebPath)
			}
			if meta.WSPath != "" {
				args = append(args, "--ws-path="+meta.WSPath)
			}
			if meta.AdminPath != "" {
				args = append(args, "--admin-path="+meta.AdminPath)
			}
			if meta.AdminPass != "" {
				args = append(args, "--admin-pass="+meta.AdminPass)
			}
		}
		return args
	}

	if meta == nil {
		return nil
	}

	if meta.Mode == modeStandalone || meta.Mode == modeHybrid {
		args := []string{"serve", "--mode=" + meta.Mode, "--id=" + sessionID, "-q"}
		if meta.Password != "" {
			args = append(args, "--pass="+meta.Password)
		}
		if meta.Dir != "" {
			args = append(args, "--dir="+meta.Dir)
		}
		if meta.Buffer > 0 {
			args = append(args, fmt.Sprintf("--buffer=%d", meta.Buffer))
		}
		if meta.Preview {
			args = append(args, "--web-preview")
		}
		if meta.Port > 0 {
			args = append(args, fmt.Sprintf("--port=%d", meta.Port))
		}
		if meta.Public {
			args = append(args, "--public")
		}
		if meta.PublicURL != "" {
			args = append(args, "--public-url="+meta.PublicURL)
		}
		if meta.WebPath != "" {
			args = append(args, "--web-path="+meta.WebPath)
		}
		if meta.WSPath != "" {
			args = append(args, "--ws-path="+meta.WSPath)
		}
		if meta.AdminPath != "" {
			args = append(args, "--admin-path="+meta.AdminPath)
		}
		if meta.AdminPass != "" {
			args = append(args, "--admin-pass="+meta.AdminPass)
		}
		return args
	}

	// Share session (host connected to external relay)
	args := []string{"--id=" + sessionID, "-q"}
	if meta.Password != "" {
		args = append(args, "--pass="+meta.Password)
	}
	if meta.ServerRelay != "" {
		args = append(args, "--server-relay="+meta.ServerRelay)
	}
	if meta.Dir != "" {
		args = append(args, "--dir="+meta.Dir)
	}
	if meta.Buffer > 0 {
		args = append(args, fmt.Sprintf("--buffer=%d", meta.Buffer))
	}
	if !meta.Preview {
		args = append(args, "--web-preview=false")
	}
	return args
}

// compareVersions compares two semver strings like "0.5.0" and "0.5.1"
// Returns -1 if v1 < v2, 0 if v1 == v2, 1 if v1 > v2
func compareVersions(v1, v2 string) int {
	if v1 == "dev" {
		return -1 // dev builds are treated as older than tagged releases
	}
	if v2 == "dev" {
		return 1
	}

	p1 := parseVersion(v1)
	p2 := parseVersion(v2)

	for i := 0; i < len(p1) && i < len(p2); i++ {
		if p1[i] < p2[i] {
			return -1
		}
		if p1[i] > p2[i] {
			return 1
		}
	}
	if len(p1) < len(p2) {
		return -1
	}
	if len(p1) > len(p2) {
		return 1
	}
	return 0
}

func parseVersion(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.Split(v, ".")
	res := make([]int, 0, len(parts))
	for _, p := range parts {
		// Strip any prerelease suffix like "-beta"
		if idx := strings.IndexAny(p, "-+"); idx != -1 {
			p = p[:idx]
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			n = 0
		}
		res = append(res, n)
	}
	return res
}
