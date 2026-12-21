package audio

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// EngineInstallResult summarizes an automated voice engine download/install attempt.
type EngineInstallResult struct {
	Engine    string       `json:"engine"`
	Installed bool         `json:"installed"`
	Message   string       `json:"message"`
	ManualCmd string       `json:"manual_cmd,omitempty"`
	Catalog   VoiceCatalog `json:"catalog"`
}

// ManagedTTSDir returns the persistent directory for downloaded TTS engines & voice models.
// On Linux systemd services running as root (where HOME/XDG_CONFIG_HOME may be unset or ephemeral),
// it stores models persistently under /var/lib/sdr-voter/tts instead of /tmp.
func ManagedTTSDir() string {
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return "/var/lib/sdr-voter/tts"
	}
	dir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		if runtime.GOOS == "linux" {
			return "/var/lib/sdr-voter/tts"
		}
		dir = os.TempDir()
	}
	return filepath.Join(dir, "sdr-voter", "tts")
}

// managedPiperBin returns the path to a user-downloaded Piper binary if present.
func managedPiperBin() string {
	name := "piper"
	if runtime.GOOS == "windows" {
		name = "piper.exe"
	}
	bases := []string{ManagedTTSDir()}
	if udir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(udir) != "" {
		alt := filepath.Join(udir, "sdr-voter", "tts")
		if alt != bases[0] {
			bases = append(bases, alt)
		}
	}
	for _, base := range bases {
		for _, p := range []string{
			filepath.Join(base, "piper", "piper", name),
			filepath.Join(base, "piper", name),
		} {
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// resolvePiperBinary returns either a system PATH piper binary or a managed downloaded one.
func resolvePiperBinary() (string, error) {
	if bin, err := exec.LookPath("piper"); err == nil {
		return bin, nil
	}
	if bin := managedPiperBin(); bin != "" {
		return bin, nil
	}
	return "", errors.New("piper binary not found")
}

// InstallVoiceEngine downloads or installs an allow-listed TTS voice engine for custom/preset speech.
// Piper Neural TTS downloads directly into the per-user config directory (no root required).
// Linux system packages (pico2wave, espeak-ng, flite) use the system package manager if permitted,
// or return a copyable manual install command when running without root/sudo privileges.
func InstallVoiceEngine(ctx context.Context, engineID string) (EngineInstallResult, error) {
	id := NormalizeVoiceEngine(engineID)
	res := EngineInstallResult{Engine: id}

	switch id {
	case EnginePiper:
		msg, err := downloadPiperAndVoices(ctx)
		res.Catalog = DiscoverVoiceCatalog()
		if err != nil {
			res.Message = err.Error()
			return res, err
		}
		res.Installed = true
		res.Message = msg
		return res, nil

	case EnginePico2Wave, EngineEspeakNG, EngineFlite:
		if runtime.GOOS != "linux" {
			err := fmt.Errorf("%s automatic install is only supported on Linux", id)
			res.Message = err.Error()
			res.Catalog = DiscoverVoiceCatalog()
			return res, err
		}
		msg, manualCmd, err := installLinuxPackageEngine(ctx, id)
		res.Catalog = DiscoverVoiceCatalog()
		res.ManualCmd = manualCmd
		if err != nil {
			res.Message = err.Error()
			return res, err
		}
		res.Installed = true
		res.Message = msg
		return res, nil

	default:
		err := fmt.Errorf("voice engine %q cannot be downloaded automatically", engineID)
		res.Message = err.Error()
		res.Catalog = DiscoverVoiceCatalog()
		return res, err
	}
}

func installLinuxPackageEngine(ctx context.Context, engineID string) (string, string, error) {
	var debPkg, dnfPkg, pacPkg, apkPkg string
	switch engineID {
	case EnginePico2Wave:
		debPkg, dnfPkg, pacPkg, apkPkg = "libttspico-utils", "", "", ""
	case EngineEspeakNG:
		debPkg, dnfPkg, pacPkg, apkPkg = "espeak-ng", "espeak-ng", "espeak-ng", "espeak-ng"
	case EngineFlite:
		debPkg, dnfPkg, pacPkg, apkPkg = "flite", "flite", "flite", "flite"
	default:
		return "", "", fmt.Errorf("unsupported package engine %q", engineID)
	}

	var mgr string
	var args []string
	var manualCmd string
	switch {
	case hasBinary("apt-get") && debPkg != "":
		mgr = "apt-get"
		args = []string{"install", "-y", debPkg}
		manualCmd = fmt.Sprintf("sudo apt-get update && sudo apt-get install -y %s", debPkg)
	case hasBinary("dnf") && dnfPkg != "":
		mgr = "dnf"
		args = []string{"install", "-y", dnfPkg}
		manualCmd = fmt.Sprintf("sudo dnf install -y %s", dnfPkg)
	case hasBinary("pacman") && pacPkg != "":
		mgr = "pacman"
		args = []string{"-S", "--noconfirm", pacPkg}
		manualCmd = fmt.Sprintf("sudo pacman -S --noconfirm %s", pacPkg)
	case hasBinary("apk") && apkPkg != "":
		mgr = "apk"
		args = []string{"add", apkPkg}
		manualCmd = fmt.Sprintf("sudo apk add %s", apkPkg)
	default:
		if engineID == EnginePico2Wave {
			return "", "sudo apt-get update && sudo apt-get install -y libttspico-utils", errors.New("libttspico-utils is only packaged on Debian/Ubuntu; try downloading Piper Neural TTS or installing espeak-ng")
		}
		return "", "", fmt.Errorf("no supported Linux package manager found for %s", engineID)
	}

	ictx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	runPrivileged := func(cmdName string, cmdArgs ...string) (string, error) {
		var cmd *exec.Cmd
		if os.Geteuid() == 0 {
			cmd = exec.CommandContext(ictx, cmdName, cmdArgs...)
		} else if hasBinary("sudo") {
			all := append([]string{"-n", cmdName}, cmdArgs...)
			cmd = exec.CommandContext(ictx, "sudo", all...)
		} else {
			return "", errors.New("root privileges required")
		}
		cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	if mgr == "apt-get" {
		_, _ = runPrivileged("apt-get", "update", "-qq")
	}
	out, err := runPrivileged(mgr, args...)
	if err != nil {
		if strings.Contains(strings.ToLower(out), "password is required") || strings.Contains(strings.ToLower(out), "root privileges") || strings.Contains(strings.ToLower(out), "permission denied") {
			return "", manualCmd, fmt.Errorf("root permission required to install %s via %s — run the command below in a terminal (or download Piper Neural TTS without sudo)", engineID, mgr)
		}
		if len(out) > 220 {
			out = out[len(out)-220:]
		}
		return "", manualCmd, fmt.Errorf("install %s failed: %v (%s)", engineID, err, out)
	}
	return fmt.Sprintf("Installed %s successfully.", engineID), "", nil
}

func hasBinary(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func downloadPiperAndVoices(ctx context.Context) (string, error) {
	var archiveURL string
	var isZip bool
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		archiveURL = "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/piper_linux_x86_64.tar.gz"
	case "linux/arm64":
		archiveURL = "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/piper_linux_aarch64.tar.gz"
	case "linux/arm":
		archiveURL = "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/piper_linux_armv7l.tar.gz"
	case "windows/amd64":
		archiveURL = "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/piper_windows_amd64.zip"
		isZip = true
	default:
		return "", fmt.Errorf("automatic Piper download is not available for %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	baseDir := filepath.Join(ManagedTTSDir(), "piper")
	voiceDir := filepath.Join(baseDir, "voices")
	if err := os.MkdirAll(voiceDir, 0o755); err != nil {
		return "", fmt.Errorf("create piper directory: %w", err)
	}

	dctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 4 * time.Minute}

	// 1. Download Piper binary if not already installed.
	if _, err := resolvePiperBinary(); err != nil {
		tmpPath := filepath.Join(baseDir, "piper-download.tmp")
		if err := downloadURLToFile(dctx, client, archiveURL, tmpPath, 96<<20); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("download Piper runtime: %w", err)
		}
		var extractErr error
		if isZip {
			extractErr = extractZipSafe(tmpPath, baseDir)
		} else {
			extractErr = extractTarGzSafe(tmpPath, baseDir)
		}
		_ = os.Remove(tmpPath)
		if extractErr != nil {
			return "", fmt.Errorf("extract Piper runtime: %w", extractErr)
		}
	}

	// 2. Download crisp US English neural voice model (en_US-lessac-medium) + config JSON.
	models := []struct {
		name string
		url  string
	}{
		{
			name: "en_US-lessac-medium.onnx",
			url:  "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/lessac/medium/en_US-lessac-medium.onnx",
		},
		{
			name: "en_US-lessac-medium.onnx.json",
			url:  "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/lessac/medium/en_US-lessac-medium.onnx.json",
		},
		{
			name: "en_GB-alan-medium.onnx",
			url:  "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_GB/alan/medium/en_GB-alan-medium.onnx",
		},
		{
			name: "en_GB-alan-medium.onnx.json",
			url:  "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_GB/alan/medium/en_GB-alan-medium.onnx.json",
		},
	}

	for _, m := range models {
		dst := filepath.Join(voiceDir, m.name)
		if st, err := os.Stat(dst); err == nil && st.Size() > 100 {
			continue
		}
		if err := downloadURLToFile(dctx, client, m.url, dst, 128<<20); err != nil {
			_ = os.Remove(dst)
			// Require at least the US voice model; UK model is bonus.
			if strings.HasPrefix(m.name, "en_US-") {
				return "", fmt.Errorf("download Piper voice model %s: %w", m.name, err)
			}
		}
	}

	if _, err := resolvePiperBinary(); err != nil {
		return "", errors.New("Piper downloaded but executable was not found after extraction")
	}
	return "Downloaded Piper Neural TTS + US/UK English studio voice models.", nil
}

func downloadURLToFile(ctx context.Context, client *http.Client, url, dst string, maxBytes int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "sdr-voter-tts-downloader")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	return os.Rename(tmp, dst)
}

func extractTarGzSafe(archivePath, dstDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	cleanDst := filepath.Clean(dstDir) + string(os.PathSeparator)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, filepath.Clean(hdr.Name))
		if !strings.HasPrefix(target, cleanDst) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, tr)
			_ = out.Close()
			if cerr != nil {
				return cerr
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) || strings.Contains(hdr.Linkname, "..") {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(target), 0o755)
			_ = os.Remove(target)
			_ = os.Symlink(hdr.Linkname, target)
		}
	}
	return nil
}

func extractZipSafe(archivePath, dstDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	cleanDst := filepath.Clean(dstDir) + string(os.PathSeparator)

	for _, zf := range zr.File {
		target := filepath.Join(dstDir, filepath.Clean(zf.Name))
		if !strings.HasPrefix(target, cleanDst) {
			continue
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		var buf bytes.Buffer
		_, rerr := io.Copy(&buf, rc)
		_ = rc.Close()
		if rerr != nil {
			return rerr
		}
		if err := os.WriteFile(target, buf.Bytes(), zf.Mode()); err != nil {
			return err
		}
	}
	return nil
}
