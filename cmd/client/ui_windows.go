package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"multifrp/internal/control"
)

type tunnelTable struct {
	walk.TableModelBase
	tunnels []control.Tunnel
}

func (t *tunnelTable) RowCount() int { return len(t.tunnels) }

func (t *tunnelTable) Value(row, column int) any {
	item := t.tunnels[row]
	switch column {
	case 0:
		return item.Name
	case 1:
		return strings.ToUpper(item.Kind())
	case 2:
		return net.JoinHostPort(item.LocalIP, strconv.Itoa(item.LocalPort))
	case 3:
		if item.Kind() == "stcp" {
			if item.State == "approved" || item.State == "paused" {
				return fmt.Sprintf("STCP 私有（授权 %d 台）", len(item.AllowedUsers))
			}
			return "STCP 私有"
		}
		return item.Address
	case 4:
		return tunnelLabel(item)
	}
	return ""
}

type visitorTable struct {
	walk.TableModelBase
	visitors []visitorView
}

func (v *visitorTable) RowCount() int { return len(v.visitors) }

func (v *visitorTable) Value(row, column int) any {
	item := v.visitors[row]
	switch column {
	case 0:
		return item.Name
	case 1:
		return item.ServerDevice
	case 2:
		if item.BindPort == 0 {
			return "未设置"
		}
		bindAddr := item.BindAddr
		if bindAddr == "" {
			bindAddr = "127.0.0.1"
		}
		return net.JoinHostPort(bindAddr, strconv.Itoa(item.BindPort))
	case 3:
		return visitorLabel(item)
	}
	return ""
}

func visitorLabel(v visitorView) string {
	if v.BindPort == 0 {
		return "未配置端口"
	}
	if !v.Enabled {
		return "本机已停止"
	}
	if v.Online {
		return "已启用 · 在线"
	}
	return "已启用 · 待暴露端上线"
}

func equalUITunnels(a, b []control.Tunnel) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ID != y.ID || x.Name != y.Name || x.Type != y.Type || x.LocalIP != y.LocalIP ||
			x.LocalPort != y.LocalPort || x.Port != y.Port || x.State != y.State ||
			x.Enabled != y.Enabled || x.Online != y.Online || x.Address != y.Address ||
			!slices.Equal(x.AllowedUsers, y.AllowedUsers) {
			return false
		}
	}
	return true
}

func tunnelLabel(t control.Tunnel) string {
	switch t.State {
	case "pending":
		return "待审批"
	case "rejected":
		return "已拒绝"
	case "paused":
		return "本机已停止"
	}
	if !t.Enabled {
		return "后台已停用"
	}
	if t.Online {
		return "在线"
	}
	return "等待连接"
}

type windowUI struct {
	window                                                     *walk.MainWindow
	table, visitorTable                                        *walk.TableView
	auto                                                       *walk.CheckBox
	status, device                                             *walk.Label
	start, bind, submit, toggle, copy, logs, updateBtn         *walk.PushButton
	visitorBind, visitorToggle, visitorCopy, visitorLogs       *walk.PushButton
	model                                                      *tunnelTable
	visitorModel                                               *visitorTable
	last                                                       pipeResponse
	mutex                                                      windows.Handle
	busy, applying, quitting                                   bool
}

func (u *windowUI) releaseMutex() {
	if u.mutex != 0 {
		_ = windows.CloseHandle(u.mutex)
		u.mutex = 0
	}
}

func runWindow() error {
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\MultiFRP.Client`))
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			_ = windows.CloseHandle(mutex)
		}
		walk.MsgBox(nil, "MultiFRP", "客户端已在运行，可从右下角托盘打开。", walk.MsgBoxIconInformation)
		return nil
	}
	if err != nil {
		if mutex != 0 {
			_ = windows.CloseHandle(mutex)
		}
		return err
	}
	u := &windowUI{model: &tunnelTable{}, visitorModel: &visitorTable{}, mutex: mutex}
	defer u.releaseMutex()
	if err := (MainWindow{
		AssignTo: &u.window, Title: "MultiFRP " + appVersion, Size: Size{Width: 920, Height: 520}, MinSize: Size{Width: 740, Height: 430},
		Font:   Font{Family: "Microsoft YaHei UI", PointSize: 9},
		Layout: VBox{Margins: Margins{Left: 18, Right: 18, Top: 16, Bottom: 14}, Spacing: 10},
		Children: []Widget{
			Composite{Layout: HBox{MarginsZero: true, Spacing: 10}, Children: []Widget{
				Label{Text: "MultiFRP", Font: Font{Family: "Microsoft YaHei UI", PointSize: 20, Bold: true}},
				Label{Text: appVersion, TextColor: walk.RGB(92, 105, 123)},
				HSpacer{},
				PushButton{AssignTo: &u.updateBtn, Text: "检查更新", OnClicked: u.checkUpdate},
				CheckBox{AssignTo: &u.auto, Text: "开机自启动（Windows 登录前）", OnCheckedChanged: u.changeAuto},
			}},
			Label{AssignTo: &u.status, Text: "正在读取后台服务…", MaxSize: Size{Width: 850}},
			Composite{Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
				PushButton{AssignTo: &u.start, Text: "启动后台服务", OnClicked: u.startService},
				PushButton{AssignTo: &u.bind, Text: "绑定设备", OnClicked: u.bindDevice},
				Label{AssignTo: &u.device, Text: "设备未绑定"}, HSpacer{},
				PushButton{AssignTo: &u.submit, Text: "申请隧道", OnClicked: u.submitTunnel},
			}},
			TabWidget{
				StretchFactor: 1,
				Pages: []TabPage{
					{
						Title:  "我的隧道（暴露本机服务）",
						Layout: VBox{Margins: Margins{Left: 8, Right: 8, Top: 8, Bottom: 8}, Spacing: 8},
						Children: []Widget{
							TableView{AssignTo: &u.table, Model: u.model, StretchFactor: 1, LastColumnStretched: true, NotSortableByHeaderClick: true,
								AlternatingRowBG: true, OnCurrentIndexChanged: u.updateButtons, OnItemActivated: u.copyAddress,
								Columns: []TableViewColumn{
									{Title: "隧道名称", Width: 175},
									{Title: "类型", Width: 65},
									{Title: "本机地址", Width: 155},
									{Title: "访问方式", Width: 230},
									{Title: "状态", Width: 120},
								}},
							Composite{Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
								PushButton{AssignTo: &u.copy, Text: "复制公网地址", OnClicked: u.copyAddress},
								PushButton{AssignTo: &u.toggle, Text: "停止所选隧道", OnClicked: u.toggleTunnel},
								HSpacer{}, PushButton{AssignTo: &u.logs, Text: "查看日志", OnClicked: u.openLogs},
							}},
						},
					},
					{
						Title:  "STCP 访问（连接远程服务）",
						Layout: VBox{Margins: Margins{Left: 8, Right: 8, Top: 8, Bottom: 8}, Spacing: 8},
						Children: []Widget{
							TableView{AssignTo: &u.visitorTable, Model: u.visitorModel, StretchFactor: 1, LastColumnStretched: true, NotSortableByHeaderClick: true,
								AlternatingRowBG: true, OnCurrentIndexChanged: u.updateButtons, OnItemActivated: u.copyVisitorAddress,
								Columns: []TableViewColumn{
									{Title: "隧道名称", Width: 200},
									{Title: "来源设备", Width: 180},
									{Title: "本机监听地址", Width: 210},
									{Title: "状态", Width: 165},
								}},
							Composite{Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
								PushButton{AssignTo: &u.visitorBind, Text: "设置本地端口", OnClicked: u.configureVisitor},
								PushButton{AssignTo: &u.visitorToggle, Text: "启用访问", OnClicked: u.toggleVisitor},
								PushButton{AssignTo: &u.visitorCopy, Text: "复制本机地址", OnClicked: u.copyVisitorAddress},
								HSpacer{}, PushButton{AssignTo: &u.visitorLogs, Text: "查看日志", OnClicked: u.openLogs},
							}},
						},
					},
				},
			},
		},
	}).Create(); err != nil {
		return err
	}
	defer u.window.Dispose()
	icon, err := makeIcon()
	if err != nil {
		return err
	}
	defer icon.Dispose()
	_ = u.window.SetIcon(icon)
	tray, err := walk.NewNotifyIcon(u.window)
	if err != nil {
		return err
	}
	defer tray.Dispose()
	if err := tray.SetIcon(icon); err != nil {
		return err
	}
	if err := tray.SetToolTip("MultiFRP"); err != nil {
		return err
	}
	show := func() { u.window.Show(); _ = u.window.BringToTop() }
	tray.MouseUp().Attach(func(_, _ int, button walk.MouseButton) {
		if button == walk.LeftButton {
			show()
		}
	})
	for _, item := range []struct {
		label string
		run   func()
	}{{"打开主窗口", show}, {"完全退出", u.exit}} {
		action := walk.NewAction()
		_ = action.SetText(item.label)
		action.Triggered().Attach(item.run)
		if err := tray.ContextMenu().Actions().Add(action); err != nil {
			return err
		}
	}
	if err := tray.SetVisible(true); err != nil {
		return err
	}
	u.window.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if !u.quitting {
			*canceled = true
			u.window.SetVisible(false)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go u.refreshLoop(ctx)
	u.window.Show()
	u.window.Run()
	return nil
}

func makeIcon() (*walk.Icon, error) {
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	fill := func(x1, y1, x2, y2 int, c color.Color) {
		draw.Draw(img, image.Rect(x1, y1, x2, y2), &image.Uniform{C: c}, image.Point{}, draw.Src)
	}
	blue := color.RGBA{R: 32, G: 92, B: 212, A: 255}
	fill(3, 1, 29, 31, blue)
	fill(1, 3, 31, 29, blue)
	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	fill(7, 7, 14, 14, white)
	fill(18, 18, 25, 25, white)
	fill(11, 11, 21, 14, white)
	fill(18, 12, 21, 21, white)
	return walk.NewIconFromImage(img)
}

func (u *windowUI) refreshLoop(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		refresh, cancel := context.WithTimeout(ctx, time.Second)
		state, automatic, err := installedService()
		var result pipeResponse
		if err == nil && state == svc.Running {
			result, err = call(refresh, pipeRequest{Action: "status"})
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		u.window.Synchronize(func() {
			if !u.busy && !u.quitting {
				u.render(state, automatic, result, err)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (u *windowUI) render(state svc.State, automatic bool, result pipeResponse, err error) {
	u.applying = true
	u.auto.SetChecked(automatic)
	u.applying = false
	u.last = result
	running := state == svc.Running && err == nil
	u.start.SetEnabled(!running)
	u.bind.SetEnabled(!running || result.DeviceID == "" || result.Status == "设备授权已撤销")
	u.submit.SetEnabled(running && result.DeviceID != "" && result.Status != "设备授权已撤销")
	u.logs.SetEnabled(running)
	u.visitorLogs.SetEnabled(running)
	switch {
	case errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST):
		_ = u.status.SetText("后台服务尚未安装，绑定设备时会请求管理员授权")
	case err != nil:
		_ = u.status.SetText("无法读取后台服务 · " + err.Error())
	case !running:
		_ = u.status.SetText("后台服务已停止")
	default:
		_ = u.status.SetText(result.Status)
	}
	if result.DeviceID == "" {
		_ = u.device.SetText("设备未连接")
	} else {
		_ = u.device.SetText(result.Origin)
	}
	if !equalUITunnels(u.model.tunnels, result.Tunnels) {
		selected, _ := u.selected()
		u.model.tunnels = result.Tunnels
		u.model.PublishRowsReset()
		for i, t := range result.Tunnels {
			if t.ID == selected.ID {
				_ = u.table.SetCurrentIndex(i)
				break
			}
		}
	}
	if !slices.Equal(u.visitorModel.visitors, result.Visitors) {
		selected, _ := u.selectedVisitor()
		u.visitorModel.visitors = result.Visitors
		u.visitorModel.PublishRowsReset()
		for i, v := range result.Visitors {
			if v.TunnelID == selected.TunnelID {
				_ = u.visitorTable.SetCurrentIndex(i)
				break
			}
		}
	}
	u.updateButtons()
}

func (u *windowUI) selected() (control.Tunnel, bool) {
	index := u.table.CurrentIndex()
	if index < 0 || index >= len(u.model.tunnels) {
		return control.Tunnel{}, false
	}
	return u.model.tunnels[index], true
}

func (u *windowUI) selectedVisitor() (visitorView, bool) {
	if u.visitorTable == nil {
		return visitorView{}, false
	}
	index := u.visitorTable.CurrentIndex()
	if index < 0 || index >= len(u.visitorModel.visitors) {
		return visitorView{}, false
	}
	return u.visitorModel.visitors[index], true
}

func (u *windowUI) updateButtons() {
	if u.table == nil || u.copy == nil || u.toggle == nil {
		return
	}
	t, ok := u.selected()
	u.copy.SetEnabled(ok && t.Address != "")
	u.toggle.SetEnabled(ok && t.Enabled && (t.State == "approved" || t.State == "paused"))
	label := "停止所选隧道"
	if t.State == "paused" {
		label = "启动所选隧道"
	}
	_ = u.toggle.SetText(label)

	if u.visitorBind != nil && u.visitorToggle != nil && u.visitorCopy != nil {
		v, vok := u.selectedVisitor()
		u.visitorBind.SetEnabled(vok)
		u.visitorToggle.SetEnabled(vok && v.BindPort > 0)
		u.visitorCopy.SetEnabled(vok && v.BindPort > 0)
		vLabel := "启用访问"
		if v.Enabled {
			vLabel = "停止访问"
		}
		_ = u.visitorToggle.SetText(vLabel)
	}
}

func (u *windowUI) copyAddress() {
	if t, ok := u.selected(); ok && t.Address != "" {
		if err := walk.Clipboard().SetText(t.Address); err != nil {
			u.message(err)
		}
	}
}

func (u *windowUI) toggleTunnel() {
	if t, ok := u.selected(); ok {
		u.request(pipeRequest{Action: "toggle", Tunnel: t}, nil)
	}
}

func (u *windowUI) configureVisitor() {
	v, ok := u.selectedVisitor()
	if !ok {
		return
	}
	bindAddr := v.BindAddr
	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}
	bindPort := ""
	if v.BindPort > 0 {
		bindPort = strconv.Itoa(v.BindPort)
	}
	values, confirmed := u.input("设置 STCP 本地端口 · "+v.Name, []field{{"本地监听 IP", bindAddr}, {"本地监听端口", bindPort}})
	if !confirmed {
		return
	}
	port, err := strconv.Atoi(values[1])
	if err != nil || port < 1 || port > 65535 {
		u.message(errors.New("请输入 1–65535 的本地端口"))
		return
	}
	u.request(pipeRequest{Action: "set-visitor", Visitor: visitorView{TunnelID: v.TunnelID, BindAddr: values[0], BindPort: port}}, nil)
}

func (u *windowUI) toggleVisitor() {
	if v, ok := u.selectedVisitor(); ok {
		u.request(pipeRequest{Action: "toggle-visitor", Visitor: v}, nil)
	}
}

func (u *windowUI) copyVisitorAddress() {
	if v, ok := u.selectedVisitor(); ok && v.BindPort > 0 {
		bindAddr := v.BindAddr
		if bindAddr == "" {
			bindAddr = "127.0.0.1"
		}
		if err := walk.Clipboard().SetText(net.JoinHostPort(bindAddr, strconv.Itoa(v.BindPort))); err != nil {
			u.message(err)
		}
	}
}

func (u *windowUI) message(err error) {
	if err != nil {
		walk.MsgBox(u.window, "MultiFRP", err.Error(), walk.MsgBoxIconError)
	}
}

func (u *windowUI) work(task func(context.Context) (pipeResponse, error), done func(pipeResponse)) {
	if u.busy {
		return
	}
	u.busy = true
	_ = u.status.SetText("正在处理…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		result, err := task(ctx)
		u.window.Synchronize(func() {
			u.busy = false
			if err != nil {
				u.message(err)
				return
			}
			if done != nil {
				done(result)
			}
		})
	}()
}

func (u *windowUI) request(request pipeRequest, done func(pipeResponse)) {
	u.work(func(ctx context.Context) (pipeResponse, error) { return call(ctx, request) }, done)
}

func (u *windowUI) configure(mode int, done func(pipeResponse)) {
	if u.busy {
		return
	}
	if err := elevate(windows.Handle(u.window.Handle()), mode); err != nil {
		u.message(err)
		return
	}
	u.work(func(ctx context.Context) (pipeResponse, error) {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			state, auto, err := installedService()
			if err == nil {
				if mode == manualStartMode && !auto {
					return pipeResponse{}, nil
				}
				if state == svc.Running && (mode == keepStartMode || auto) {
					return call(ctx, pipeRequest{Action: "status"})
				}
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				return pipeResponse{}, errors.New("未能完成后台服务设置，请检查管理员授权")
			}
		}
	}, done)
}

func (u *windowUI) changeAuto() {
	if u.applying {
		return
	}
	mode := manualStartMode
	if u.auto.Checked() {
		mode = autoStartMode
	}
	u.configure(mode, nil)
}

func (u *windowUI) startService() { u.configure(keepStartMode, nil) }

func (u *windowUI) bindDevice() {
	if u.busy {
		return
	}
	if state, _, err := installedService(); err != nil || state != svc.Running {
		u.configure(keepStartMode, func(result pipeResponse) { u.last = result; u.bindDevice() })
		return
	}
	name, _ := os.Hostname()
	values, ok := u.input("绑定设备", []field{{"管理端地址", u.last.Origin}, {"一次性邀请码", ""}, {"设备名称", name}})
	if ok {
		u.request(pipeRequest{Action: "enroll", Origin: values[0], Code: values[1], Name: values[2]}, nil)
	}
}

func (u *windowUI) submitTunnel() {
	var dlg *walk.Dialog
	var accept, cancel *walk.PushButton
	var kindBox *walk.ComboBox
	var nameEdit, ipEdit, portEdit *walk.LineEdit
	var name, kind, localIP string
	var port int
	result, err := (Dialog{
		AssignTo: &dlg, Title: "申请隧道", DefaultButton: &accept, CancelButton: &cancel, Layout: VBox{},
		Children: []Widget{
			Label{Text: "隧道类型"},
			ComboBox{AssignTo: &kindBox, Model: []string{"TCP 公网隧道", "STCP 私有隧道"}, CurrentIndex: 0},
			Label{Text: "隧道名称"},
			LineEdit{AssignTo: &nameEdit, MinSize: Size{Width: 355}},
			Label{Text: "本机 IP"},
			LineEdit{AssignTo: &ipEdit, Text: "127.0.0.1", MinSize: Size{Width: 355}},
			Label{Text: "本机端口"},
			LineEdit{AssignTo: &portEdit, MinSize: Size{Width: 355}},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &accept, Text: "确认", OnClicked: func() {
					name = strings.TrimSpace(nameEdit.Text())
					localIP = strings.TrimSpace(ipEdit.Text())
					rawPort := strings.TrimSpace(portEdit.Text())
					if name == "" || localIP == "" || rawPort == "" {
						u.message(errors.New("请完整填写隧道名称、本机 IP 和端口"))
						return
					}
					parsedPort, convErr := strconv.Atoi(rawPort)
					if convErr != nil || parsedPort < 1 || parsedPort > 65535 {
						u.message(errors.New("请输入 1–65535 的本机端口"))
						return
					}
					kind = "tcp"
					if kindBox.CurrentIndex() == 1 {
						kind = "stcp"
					}
					port = parsedPort
					dlg.Accept()
				}},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}).Run(u.window)
	if err != nil {
		u.message(err)
		return
	}
	if result != walk.DlgCmdOK {
		return
	}
	u.request(pipeRequest{Action: "submit", Tunnel: control.Tunnel{Name: name, Type: kind, LocalIP: localIP, LocalPort: port}}, nil)
}

type field struct{ label, initial string }

func (u *windowUI) input(title string, fields []field) ([]string, bool) {
	var dlg *walk.Dialog
	var accept, cancel *walk.PushButton
	inputs := make([]*walk.LineEdit, len(fields))
	values := make([]string, len(fields))
	widgets := []Widget{}
	for i, item := range fields {
		widgets = append(widgets, Label{Text: item.label}, LineEdit{AssignTo: &inputs[i], Text: item.initial, MinSize: Size{Width: 355}})
	}
	widgets = append(widgets, Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
		HSpacer{}, PushButton{AssignTo: &accept, Text: "确认", OnClicked: func() {
			for i, input := range inputs {
				values[i] = strings.TrimSpace(input.Text())
				if values[i] == "" {
					u.message(fmt.Errorf("请输入%s", fields[i].label))
					return
				}
			}
			dlg.Accept()
		}}, PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dlg.Cancel() }},
	}})
	result, err := (Dialog{AssignTo: &dlg, Title: title, DefaultButton: &accept, CancelButton: &cancel, Layout: VBox{}, Children: widgets}).Run(u.window)
	if err != nil {
		u.message(err)
	}
	return values, err == nil && result == walk.DlgCmdOK
}

func (u *windowUI) openLogs() {
	u.request(pipeRequest{Action: "logs"}, func(result pipeResponse) {
		_, err := (Dialog{Title: "MultiFRP 日志", Size: Size{Width: 740, Height: 425}, MinSize: Size{Width: 480, Height: 250}, Layout: VBox{},
			Children: []Widget{TextEdit{Text: result.Log, ReadOnly: true, VScroll: true, StretchFactor: 1}},
		}).Run(u.window)
		u.message(err)
	})
}

func (u *windowUI) exit() {
	u.work(func(ctx context.Context) (pipeResponse, error) {
		state, _, err := installedService()
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || (err == nil && state == svc.Stopped) {
			return pipeResponse{}, nil
		}
		if err != nil {
			return pipeResponse{}, err
		}
		if state == svc.Running {
			_, quitErr := call(ctx, pipeRequest{Action: "quit"})
			if quitErr != nil && !errors.Is(quitErr, io.EOF) && !errors.Is(quitErr, windows.ERROR_BROKEN_PIPE) {
				return pipeResponse{}, quitErr
			}
		}
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			if state, _, err := installedService(); err == nil && state == svc.Stopped {
				return pipeResponse{}, nil
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				return pipeResponse{}, errors.New("后台服务尚未停止，请重试")
			}
		}
	}, func(pipeResponse) { u.quitting = true; walk.App().Exit(0) })
}

func (u *windowUI) checkUpdate() {
	if u.busy {
		return
	}
	u.busy = true
	_ = u.status.SetText("正在检查新版本…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		info, err := fetchLatestRelease(ctx)
		cancel()
		u.window.Synchronize(func() {
			u.busy = false
			if err != nil {
				u.message(err)
				return
			}
			if !isNewerVersion(appVersion, info.Tag) {
				walk.MsgBox(u.window, "MultiFRP", fmt.Sprintf("当前已是最新版本（%s）。", appVersion), walk.MsgBoxIconInformation)
				return
			}
			sizeText := ""
			if info.Size > 0 {
				sizeText = fmt.Sprintf("（约 %.1f MB）", float64(info.Size)/(1024*1024))
			}
			prompt := fmt.Sprintf("发现新版本 %s%s，当前版本为 %s。\n\n是否立即下载更新？更新完成后将自动重启客户端，原有绑定与隧道配置会完整保留。", info.Tag, sizeText, appVersion)
			if walk.MsgBox(u.window, "发现新版本", prompt, walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
				return
			}
			u.downloadAndApplyUpdate(info)
		})
	}()
}

func (u *windowUI) downloadAndApplyUpdate(info releaseInfo) {
	if u.busy {
		return
	}
	u.busy = true
	_ = u.status.SetText("正在下载新版本 " + info.Tag + "…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		tempExe, err := downloadRelease(ctx, info)
		cancel()
		u.window.Synchronize(func() {
			u.busy = false
			if err != nil {
				u.message(err)
				return
			}
			_ = u.status.SetText("正在启动更新程序…")
			if err := launchUpdater(windows.Handle(u.window.Handle()), tempExe); err != nil {
				_ = os.Remove(tempExe)
				u.message(fmt.Errorf("无法启动更新程序：%w", err))
				return
			}
			u.releaseMutex()
			u.quitting = true
			walk.App().Exit(0)
		})
	}()
}
