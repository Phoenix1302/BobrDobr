package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNoReleaseFound    = errors.New("no releases found on update server")
	ErrNoInstallerAsset  = errors.New("release does not contain a setup installer asset")
	ErrDownloadCancelled = errors.New("update download was cancelled")
)

const (
	DefaultGitHubRepo = "Phoenix1302/BobrDobr"
	UserAgent         = "BobrDobr-Updater/1.4.3"
)

// ReleaseInfo holds metadata for a published application release.
type ReleaseInfo struct {
	Version     string    `json:"version"`
	TagName     string    `json:"tag_name"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	DownloadURL string    `json:"download_url"`
	HTMLURL     string    `json:"html_url"`
	AssetSize   int64     `json:"asset_size"`
	Digest      string    `json:"-"`
	PublishedAt time.Time `json:"published_at"`
}

// GitHubReleaseJSON represents the payload from GitHub Releases API.
type GitHubReleaseJSON struct {
	TagName     string         `json:"tag_name"`
	Name        string         `json:"name"`
	Body        string         `json:"body"`
	HTMLURL     string         `json:"html_url"`
	PublishedAt string         `json:"published_at"`
	Assets      []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"`
}

// CompareVersions returns:
//
//	1 if v1 > v2
//
// -1 if v1 < v2
//
//	0 if v1 == v2
func CompareVersions(v1, v2 string) int {
	cleanV1 := strings.TrimLeft(strings.TrimSpace(v1), "vV")
	cleanV2 := strings.TrimLeft(strings.TrimSpace(v2), "vV")

	parts1 := splitVersion(cleanV1)
	parts2 := splitVersion(cleanV2)

	maxLen := len(parts1)
	if len(parts2) > maxLen {
		maxLen = len(parts2)
	}

	for i := 0; i < maxLen; i++ {
		num1 := 0
		if i < len(parts1) {
			num1 = parts1[i]
		}
		num2 := 0
		if i < len(parts2) {
			num2 = parts2[i]
		}

		if num1 > num2 {
			return 1
		}
		if num1 < num2 {
			return -1
		}
	}

	return 0
}

func splitVersion(v string) []int {
	re := regexp.MustCompile(`\d+`)
	matches := re.FindAllString(v, -1)
	nums := make([]int, 0, len(matches))
	for _, m := range matches {
		if n, err := strconv.Atoi(m); err == nil {
			nums = append(nums, n)
		}
	}
	return nums
}

// CheckUpdate checks GitHub Releases API for a newer version of BobrDobr VPN.
func CheckUpdate(ctx context.Context, repo, currentVersion string) (*ReleaseInfo, bool, error) {
	if repo == "" {
		repo = DefaultGitHubRepo
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("failed to create update request: %w", err)
	}

	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("failed to query update server: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, ErrNoReleaseFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("update server returned HTTP %d", resp.StatusCode)
	}

	var ghRelease GitHubReleaseJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&ghRelease); err != nil {
		return nil, false, fmt.Errorf("failed to parse release metadata: %w", err)
	}

	var installerURL string
	var assetSize int64
	var digest string

	// Only accept the installer published for this release, not a worker or helper.
	for _, asset := range ghRelease.Assets {
		lower := strings.ToLower(asset.Name)
		if lower == "bobrdobr-setup.exe" || lower == "bobrdobr-setup-v"+strings.ToLower(strings.TrimLeft(ghRelease.TagName, "vV"))+".exe" {
			installerURL = asset.BrowserDownloadURL
			assetSize = asset.Size
			digest = asset.Digest
			break
		}
	}

	relVersion := strings.TrimLeft(ghRelease.TagName, "vV")
	pubTime, _ := time.Parse(time.RFC3339, ghRelease.PublishedAt)

	htmlURL := ghRelease.HTMLURL
	if htmlURL == "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, ghRelease.TagName)
	}

	info := &ReleaseInfo{
		Version:     relVersion,
		TagName:     ghRelease.TagName,
		Title:       ghRelease.Name,
		Description: ghRelease.Body,
		DownloadURL: installerURL,
		HTMLURL:     htmlURL,
		AssetSize:   assetSize,
		Digest:      digest,
		PublishedAt: pubTime,
	}

	hasUpdate := CompareVersions(relVersion, currentVersion) > 0
	return info, hasUpdate, nil
}

// GetUpdatesDir returns the dedicated updates folder in LocalAppData (or fallback AppData / Temp).
func GetUpdatesDir() string {
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		localAppData = os.Getenv("APPDATA")
	}
	if localAppData == "" {
		home, _ := os.UserHomeDir()
		if home != "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		} else {
			localAppData = os.TempDir()
		}
	}
	return filepath.Join(localAppData, "BobrDobr", "updates")
}

// CleanupOldInstallers removes all downloaded installers (.exe) and temporary download files (.tmp)
// from the updates directory and legacy temporary update locations.
func CleanupOldInstallers() error {
	dirs := []string{
		GetUpdatesDir(),
		filepath.Join(os.TempDir(), "BobrDobr-Update"),
	}

	var errs []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			errs = append(errs, fmt.Sprintf("cannot read dir %s: %v", dir, err))
			continue
		}

		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			lower := strings.ToLower(entry.Name())
			if strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".tmp") {
				fullPath := filepath.Join(dir, entry.Name())
				if rErr := os.Remove(fullPath); rErr != nil {
					errs = append(errs, fmt.Sprintf("cannot remove %s: %v", fullPath, rErr))
				}
			}
		}
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// DownloadInstaller downloads the installer file to a local updates folder with progress reporting.
func DownloadInstaller(ctx context.Context, release *ReleaseInfo, progressFn func(percent int)) (string, error) {
	if release == nil || release.DownloadURL == "" {
		return "", ErrNoInstallerAsset
	}
	u, err := url.Parse(release.DownloadURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || !strings.HasPrefix(u.Path, "/"+DefaultGitHubRepo+"/releases/download/") {
		return "", errors.New("invalid release asset URL")
	}
	return download(ctx, release, progressFn)
}

func download(ctx context.Context, release *ReleaseInfo, progressFn func(int)) (string, error) {
	digest, ok := strings.CutPrefix(release.Digest, "sha256:")
	if _, err := hex.DecodeString(digest); !ok || len(digest) != sha256.Size*2 || err != nil || release.AssetSize <= 0 || release.AssetSize > 256<<20 {
		return "", errors.New("release lacks valid size or SHA-256; installation cancelled")
	}

	updatesDir := GetUpdatesDir()
	if err := os.MkdirAll(updatesDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create updates directory: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, release.DownloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create download request: %w", err)
	}
	req.Header.Set("User-Agent", UserAgent)

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download installer: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download server returned HTTP %d", resp.StatusCode)
	}

	out, err := os.CreateTemp(updatesDir, "BobrDobr-Setup-*.tmp")
	if err != nil {
		return "", fmt.Errorf("failed to create temporary download file: %w", err)
	}

	tempPath := out.Name()
	defer os.Remove(tempPath)
	defer out.Close()
	hash := sha256.New()
	if progressFn != nil {
		progressFn(0)
	}

	totalBytes := release.AssetSize
	var downloaded int64
	buf := make([]byte, 32*1024)
	lastReportedPercent := 0

	for {
		select {
		case <-ctx.Done():
			out.Close()
			_ = os.Remove(tempPath)
			return "", ErrDownloadCancelled
		default:
		}

		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			if downloaded+int64(n) > totalBytes {
				return "", errors.New("installer exceeds release size")
			}
			hash.Write(buf[:n])
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				out.Close()
				_ = os.Remove(tempPath)
				return "", fmt.Errorf("failed writing installer data: %w", wErr)
			}
			downloaded += int64(n)

			if totalBytes > 0 && progressFn != nil {
				pct := int((downloaded * 100) / totalBytes)
				if pct > 100 {
					pct = 100
				}
				if pct != lastReportedPercent {
					lastReportedPercent = pct
					progressFn(pct)
				}
			}
		}

		if rErr != nil {
			if rErr == io.EOF {
				break
			}
			out.Close()
			_ = os.Remove(tempPath)
			return "", fmt.Errorf("error during installer download: %w", rErr)
		}
	}

	if err := out.Close(); err != nil {
		_ = os.Remove(tempPath)
		return "", fmt.Errorf("failed to close downloaded file: %w", err)
	}

	if downloaded != totalBytes || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), digest) {
		return "", errors.New("installer failed release integrity check")
	}
	installerPath := strings.TrimSuffix(tempPath, ".tmp") + ".exe"
	if err := os.Rename(tempPath, installerPath); err != nil {
		return "", fmt.Errorf("failed to finalize installer file: %w", err)
	}

	if progressFn != nil {
		progressFn(100)
	}

	return installerPath, nil
}

// LaunchInstallerAndExit executes the installer in upgrade mode and terminates the running client.
func LaunchInstallerAndExit(installerPath string, release *ReleaseInfo, silent bool) error {
	f, err := openInstaller(installerPath)
	if err != nil {
		return err
	}
	defer f.Close()
	if release == nil || release.AssetSize <= 0 || release.AssetSize > 256<<20 {
		return errors.New("invalid installer size")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, release.AssetSize+1))
	if err != nil || n != release.AssetSize || !strings.EqualFold(fmt.Sprintf("sha256:%x", h.Sum(nil)), release.Digest) {
		return errors.New("installer changed before launch")
	}

	args := []string{"/UPDATE"}
	if silent {
		args = append(args, "/CLOSEAPPLICATIONS", "/SILENT", "/NORESTART")
	}

	cmd := exec.Command(installerPath, args...)
	cmd.Dir = filepath.Dir(installerPath)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch installer: %w", err)
	}

	return nil
}
