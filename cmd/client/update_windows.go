package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

var appVersion = "dev"

const githubLatestReleaseAPI = "https://api.github.com/repos/BeiPoer/multi-frp/releases/latest"

type releaseInfo struct {
	Tag         string
	AssetName   string
	DownloadURL string
	Size        int64
}

func fetchLatestRelease(ctx context.Context) (releaseInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestReleaseAPI, nil)
	if err != nil {
		return releaseInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "MultiFRP/"+appVersion)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return releaseInfo{}, fmt.Errorf("无法连接 GitHub 检查更新：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return releaseInfo{}, fmt.Errorf("检查更新失败（GitHub 返回 HTTP %d）", resp.StatusCode)
	}

	var payload struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return releaseInfo{}, fmt.Errorf("解析版本信息失败：%w", err)
	}
	tag := strings.TrimSpace(payload.TagName)
	if tag == "" {
		return releaseInfo{}, errors.New("未获取到最新版本号")
	}

	preferred := fmt.Sprintf("MultiFRP-%s-windows-amd64.exe", tag)
	var chosen *releaseInfo
	for _, asset := range payload.Assets {
		if asset.Name == preferred {
			chosen = &releaseInfo{Tag: tag, AssetName: asset.Name, DownloadURL: asset.BrowserDownloadURL, Size: asset.Size}
			break
		}
		if chosen == nil && (asset.Name == "MultiFRP-windows-amd64.exe" || strings.HasSuffix(strings.ToLower(asset.Name), "-windows-amd64.exe")) {
			chosen = &releaseInfo{Tag: tag, AssetName: asset.Name, DownloadURL: asset.BrowserDownloadURL, Size: asset.Size}
		}
	}
	if chosen == nil {
		return releaseInfo{}, fmt.Errorf("版本 %s 中未找到 Windows amd64 安装包", tag)
	}
	if !allowedDownloadURL(chosen.DownloadURL) {
		return releaseInfo{}, errors.New("更新包下载地址不受信任")
	}
	return *chosen, nil
}

func allowedDownloadURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "github.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

func parseSemver(v string) (major, minor, patch int, prerelease bool, ok bool) {
	s := strings.TrimPrefix(strings.TrimSpace(v), "v")
	if s == "" {
		return 0, 0, 0, false, false
	}
	if base, _, hasPre := strings.Cut(s, "-"); hasPre {
		s = base
		prerelease = true
	}
	if base, _, hasBuild := strings.Cut(s, "+"); hasBuild {
		s = base
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, false, false
	}
	var nums [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return 0, 0, 0, false, false
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], prerelease, true
}

func isNewerVersion(current, latest string) bool {
	lMaj, lMin, lPat, lPre, lOK := parseSemver(latest)
	if !lOK {
		return false
	}
	cMaj, cMin, cPat, cPre, cOK := parseSemver(current)
	if !cOK {
		// 本地开发构建或未知版本号时允许升级到最新正式版。
		return true
	}
	if lMaj != cMaj {
		return lMaj > cMaj
	}
	if lMin != cMin {
		return lMin > cMin
	}
	if lPat != cPat {
		return lPat > cPat
	}
	return cPre && !lPre
}

func sanitizeTag(tag string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(tag) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "latest"
	}
	return b.String()
}

func downloadRelease(ctx context.Context, info releaseInfo) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.DownloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "MultiFRP/"+appVersion)

	client := &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("下载重定向次数过多")
			}
			if !allowedDownloadURL(req.URL.String()) {
				return errors.New("更新包重定向地址不受信任")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载更新包失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载更新包失败（HTTP %d）", resp.StatusCode)
	}

	tempPath := filepath.Join(os.TempDir(), fmt.Sprintf("MultiFRP-update-%s-%d.exe", sanitizeTag(info.Tag), time.Now().UnixNano()))
	file, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0700)
	if err != nil {
		return "", err
	}
	written, copyErr := io.Copy(file, io.LimitReader(resp.Body, 128<<20))
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(tempPath)
		return "", fmt.Errorf("保存更新包失败：%w", err)
	}
	if written < 1<<20 {
		_ = os.Remove(tempPath)
		return "", errors.New("下载的更新包不完整")
	}
	if !isWindowsPE(tempPath) {
		_ = os.Remove(tempPath)
		return "", errors.New("下载的文件不是有效的 Windows 可执行程序")
	}
	return tempPath, nil
}

func isWindowsPE(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var header [2]byte
	_, err = io.ReadFull(file, header[:])
	return err == nil && header[0] == 'M' && header[1] == 'Z'
}

func launchUpdater(hwnd windows.Handle, tempExe string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := fmt.Sprintf(`--apply-update %d "%s"`, os.Getpid(), self)
	return windows.ShellExecute(
		hwnd,
		windows.StringToUTF16Ptr("runas"),
		windows.StringToUTF16Ptr(tempExe),
		windows.StringToUTF16Ptr(args),
		nil,
		1,
	)
}

func waitForProcessExit(pid int, timeout time.Duration) {
	if pid <= 0 {
		return
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(handle)
	_, _ = windows.WaitForSingleObject(handle, uint32(timeout/time.Millisecond))
}

func applyUpdate(oldPID int, originExe string) error {
	waitForProcessExit(oldPID, 15*time.Second)

	self, err := os.Executable()
	if err != nil {
		return err
	}
	installed := filepath.Join(installDir(), "MultiFRP.exe")
	relaunch := installed

	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()

	service, err := manager.OpenService(serviceName)
	if err == nil {
		defer service.Close()
		status, queryErr := service.Query()
		if queryErr != nil {
			return queryErr
		}
		wasRunning := status.State != svc.Stopped
		if err := upgradeServiceBinary(service, &status); err != nil {
			return err
		}
		if wasRunning && status.State == svc.Stopped {
			if err := service.Start(); err != nil {
				return fmt.Errorf("重启新版后台服务失败：%w", err)
			}
		}
	} else if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		target := strings.TrimSpace(originExe)
		if target == "" || equalPath(self, target) {
			if err := os.MkdirAll(installDir(), 0755); err != nil {
				return err
			}
			target = installed
		}
		if err := copyExecutable(self, target); err != nil {
			return fmt.Errorf("覆盖客户端程序失败：%w", err)
		}
		relaunch = target
	} else {
		return err
	}

	// 通过 explorer.exe 以当前桌面普通用户身份重新拉起新版客户端。
	if err := exec.Command("explorer.exe", relaunch).Start(); err != nil {
		return fmt.Errorf("更新已完成，但自动重开失败（请手动打开 %s）：%w", relaunch, err)
	}
	return nil
}
