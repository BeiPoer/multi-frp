package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/lxn/walk"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func main() {
	var err error
	args := os.Args[1:]
	switch {
	case len(args) == 2 && args[0] == "--service":
		err = svc.Run(serviceName, serviceHandler{args[1]})
		if err != nil {
			os.Exit(1)
		}
	case len(args) == 2 && args[0] == "--install":
		err = installAndLaunch(args[1])
	case len(args) == 3 && args[0] == "--configure":
		mode, parseErr := strconv.Atoi(args[1])
		if parseErr != nil {
			err = parseErr
		} else {
			err = configureService(mode, args[2])
		}
	case len(args) == 3 && args[0] == "--apply-update":
		pid, parseErr := strconv.Atoi(args[1])
		if parseErr != nil {
			err = parseErr
		} else {
			err = applyUpdate(pid, args[2])
		}
	case len(args) == 0:
		err = runEntry()
	default:
		err = errors.New("无法识别的启动参数")
	}
	if err != nil {
		walk.MsgBox(nil, "MultiFRP", err.Error(), walk.MsgBoxIconError)
	}
}

func installedExePath() string { return filepath.Join(installDir(), "MultiFRP.exe") }

func runEntry() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	installed := installedExePath()
	if equalPath(self, installed) {
		return runWindow()
	}
	return runInstallerPrompt(self, installed)
}

func clientWindowRunning() bool {
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\MultiFRP.Client`))
	if mutex != 0 {
		_ = windows.CloseHandle(mutex)
	}
	return errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}

func runInstallerPrompt(self, installed string) error {
	_, statErr := os.Stat(installed)
	switch {
	case errors.Is(statErr, os.ErrNotExist):
		msg := fmt.Sprintf("MultiFRP 需要安装到以下路径后才能使用：\n%s\n\n是否立即安装？安装完成后将自动打开该程序。", installed)
		if walk.MsgBox(nil, "安装 MultiFRP", msg, walk.MsgBoxYesNo|walk.MsgBoxIconInformation) != walk.DlgCmdYes {
			return nil
		}
		return elevateInstall()
	case statErr != nil:
		return fmt.Errorf("无法检查已安装程序状态：%w", statErr)
	case sameFileContent(self, installed):
		msg := fmt.Sprintf("本软件已经安装在：\n%s\n\n是否立即打开已安装的程序？", installed)
		if walk.MsgBox(nil, "MultiFRP 已安装", msg, walk.MsgBoxYesNo|walk.MsgBoxIconInformation) != walk.DlgCmdYes {
			return nil
		}
		return launchInstalledUI(installed)
	default:
		if clientWindowRunning() {
			msg := fmt.Sprintf("检测到 MultiFRP 正在运行（可能在右下角托盘）。\n\n请先右键托盘图标选择「完全退出」，再重新运行此程序更新 %s。", installed)
			walk.MsgBox(nil, "更新 MultiFRP", msg, walk.MsgBoxIconWarning)
			return nil
		}
		msg := fmt.Sprintf("本软件已经安装在：\n%s\n\n当前程序与已安装版本不同，是否立即更新？（原有设备绑定与隧道配置会完整保留，更新完成后将自动打开该程序）", installed)
		if walk.MsgBox(nil, "更新 MultiFRP", msg, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
			return nil
		}
		return elevateInstall()
	}
}

func elevateInstall() error {
	identity, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := fmt.Sprintf("--install %s", identity.User.Sid.String())
	return windows.ShellExecute(0, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(exe), windows.StringToUTF16Ptr(args), nil, 1)
}

func installAndLaunch(owner string) error {
	if err := configureService(keepStartMode, owner); err != nil {
		return err
	}
	return launchInstalledUI(installedExePath())
}

func launchInstalledUI(path string) error {
	if err := exec.Command("explorer.exe", path).Start(); err != nil {
		return fmt.Errorf("无法自动打开 %s：%w", path, err)
	}
	return nil
}

func installDir() string { return filepath.Join(os.Getenv("ProgramFiles"), "MultiFRP") }

const (
	keepStartMode   = -1
	manualStartMode = 0
	autoStartMode   = 1
)

func configureService(mode int, owner string) error {
	if mode < keepStartMode || mode > autoStartMode {
		return errors.New("无效的服务启动模式")
	}
	if _, err := windows.StringToSid(owner); err != nil {
		return err
	}
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	service, err := manager.OpenService(serviceName)
	created := false
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		service, err = installService(manager, owner)
		created = err == nil
	}
	if err != nil {
		return err
	}
	defer service.Close()
	config, err := service.Config()
	if err != nil {
		return err
	}
	if mode != keepStartMode {
		startType := uint32(mgr.StartManual)
		if mode == autoStartMode {
			startType = mgr.StartAutomatic
		}
		if config.StartType != startType {
			config.StartType = startType
			config.DelayedAutoStart = false
			if err := service.UpdateConfig(config); err != nil {
				return err
			}
		}
	}
	status, err := service.Query()
	if err != nil {
		return err
	}
	wasRunning := status.State != svc.Stopped
	if !created {
		if err := upgradeServiceBinary(service, &status); err != nil {
			return err
		}
	}
	// Clearing automatic startup is independent of the current service state.
	if status.State == svc.Stopped && (mode != manualStartMode || wasRunning) {
		return service.Start()
	}
	return nil
}

func upgradeServiceBinary(service *mgr.Service, status *svc.Status) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	installed := filepath.Join(installDir(), "MultiFRP.exe")
	if equalPath(self, installed) || sameFileContent(self, installed) {
		return nil
	}
	if status.State != svc.Stopped {
		if status.State != svc.StopPending {
			if _, err := service.Control(svc.Stop); err != nil {
				return fmt.Errorf("停止旧版后台服务失败：%w", err)
			}
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			current, err := service.Query()
			if err != nil {
				return err
			}
			*status = current
			if current.State == svc.Stopped {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if status.State != svc.Stopped {
			return errors.New("等待旧版后台服务停止超时，请先完全退出后再试")
		}
	}
	if err := os.MkdirAll(installDir(), 0755); err != nil {
		return err
	}
	if err := copyExecutable(self, installed); err != nil {
		return fmt.Errorf("更新后台服务程序失败：%w", err)
	}
	return nil
}

func copyExecutable(src, dst string) error {
	binary, err := os.Open(src)
	if err != nil {
		return err
	}
	defer binary.Close()
	target, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(target, binary)
	return errors.Join(copyErr, target.Close())
}

func fileSHA256(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}

func sameFileContent(a, b string) bool {
	sumA, err := fileSHA256(a)
	if err != nil {
		return false
	}
	sumB, err := fileSHA256(b)
	if err != nil {
		return false
	}
	return bytes.Equal(sumA, sumB)
}

func installService(manager *mgr.Mgr, owner string) (*mgr.Service, error) {
	base := installDir()
	if !filepath.IsAbs(base) {
		return nil, errors.New("无法识别 Program Files 目录")
	}
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, err
	}
	if err := restrictData(data); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	installed := filepath.Join(base, "MultiFRP.exe")
	if !equalPath(self, installed) {
		if err := copyExecutable(self, installed); err != nil {
			return nil, err
		}
	}
	service, err := manager.CreateService(serviceName, installed, mgr.Config{
		DisplayName: "MultiFRP", Description: "Runs approved MultiFRP tunnels before Windows sign-in.",
		StartType: mgr.StartManual, ServiceStartName: `NT AUTHORITY\LocalService`,
	}, "--service", owner)
	if err != nil {
		return nil, err
	}
	actions := []mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 5 * time.Second}}
	if err := service.SetRecoveryActions(actions, 86400); err != nil {
		service.Close()
		return nil, err
	}
	return service, nil
}

func equalPath(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

func restrictData(path string) error {
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;LS)")
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func installedService() (svc.State, bool, error) {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, false, err
	}
	defer windows.CloseServiceHandle(manager)
	name := windows.StringToUTF16Ptr(serviceName)
	handle, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, false, err
	}
	service := &mgr.Service{Name: serviceName, Handle: handle}
	defer service.Close()
	state, err := service.Query()
	if err != nil {
		return 0, false, err
	}
	config, err := service.Config()
	return state.State, config.StartType == mgr.StartAutomatic, err
}

func elevate(hwnd windows.Handle, mode int) error {
	identity, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := fmt.Sprintf("--configure %d %s", mode, identity.User.Sid.String())
	return windows.ShellExecute(hwnd, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(exe), windows.StringToUTF16Ptr(args), nil, 1)
}

func call(ctx context.Context, request pipeRequest) (pipeResponse, error) {
	state, _, err := installedService()
	if err != nil {
		return pipeResponse{}, err
	}
	if state != svc.Running {
		return pipeResponse{}, errors.New("后台服务未运行")
	}
	const access = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES
	conn, err := winio.DialPipeAccess(ctx, pipePath, access)
	if err != nil {
		return pipeResponse{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return pipeResponse{}, err
	}
	var response pipeResponse
	if err := json.NewDecoder(io.LimitReader(conn, 512<<10)).Decode(&response); err != nil {
		return pipeResponse{}, err
	}
	if response.Error != "" {
		return response, errors.New(response.Error)
	}
	return response, nil
}
