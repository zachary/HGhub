package main

import (
	"embed"
	"log"
	"os"
	"path/filepath"
	"runtime"

	"hghub/internal/hpp"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed build/appicon.png
var appIcon []byte

func init() {
	application.RegisterEvent[bool]("hghub:window-resized")
	application.RegisterEvent[bool]("hghub:theme")
}

func main() {
	dataDir := defaultDataDir()
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatal("无法创建应用数据目录: ", err)
	}
	hpp.BindSecurity(dataDir)
	hpp.BindProxy(dataDir)

	manager, err := hpp.OpenManager(filepath.Join(dataDir, "hpp"), nil, false)
	if err != nil {
		log.Fatal("无法初始化插件宿主: ", err)
	}
	state, err := loadWindowState(dataDir)
	if err != nil {
		log.Fatal(err)
	}
	initial := state.initial()

	service := &BridgeService{manager: manager, dataDir: dataDir, state: state}

	app := application.New(application.Options{
		Name:        "HGhub",
		Description: "HGhub · 插件视频播放器",
		Icon:        appIcon,
		Services: []application.Service{
			application.NewService(service),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.hghub.player",
			OnSecondInstanceLaunch: func(_ application.SecondInstanceData) {
				if service.window != nil {
					service.window.Show()
					service.window.Focus()
				}
			},
		},
		OnShutdown: func() {
			state.update(service.window)
			state.save()
			manager.Shutdown()
		},
	})
	service.app = app

	windowOpts := application.WebviewWindowOptions{
		Name:             "main",
		Title:            "HGhub",
		Width:            int(initial.Width),
		Height:           int(initial.Height),
		MinWidth:         900,
		MinHeight:        620,
		Frameless:        runtime.GOOS != "darwin",
		BackgroundColour: application.NewRGB(26, 26, 26),
		URL:              "/",
	}
	if runtime.GOOS == "darwin" {
		windowOpts.Mac = application.MacWindow{
			TitleBar:                application.MacTitleBarHiddenInset,
			InvisibleTitleBarHeight: 50,
			Backdrop:                application.MacBackdropNormal,
		}
	}
	window := app.Window.NewWithOptions(windowOpts)
	service.window = window

	if initial.Maximized {
		window.Maximise()
	} else {
		window.Center()
	}

	window.OnWindowEvent(events.Common.WindowDidResize, func(_ *application.WindowEvent) {
		state.update(window)
		app.Event.Emit("hghub:window-resized", true)
	})
	window.OnWindowEvent(events.Common.WindowMaximise, func(_ *application.WindowEvent) {
		state.update(window)
		app.Event.Emit("hghub:window-resized", true)
	})
	window.OnWindowEvent(events.Common.WindowUnMaximise, func(_ *application.WindowEvent) {
		state.update(window)
		app.Event.Emit("hghub:window-resized", true)
	})
	window.RegisterHook(events.Common.WindowClosing, func(_ *application.WindowEvent) {
		state.update(window)
		state.save()
	})

	app.Event.OnApplicationEvent(events.Common.ThemeChanged, func(event *application.ApplicationEvent) {
		app.Event.Emit("hghub:theme", event.Context().IsDarkMode())
	})

	setupMenu(app, window)
	if runtime.GOOS == "darwin" {
		setupTray(app, window)
	}

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

func setupMenu(app *application.App, window *application.WebviewWindow) {
	menu := app.NewMenu()
	if runtime.GOOS == "darwin" {
		menu.AddRole(application.AppMenu)
	}
	menu.AddRole(application.EditMenu)
	menu.AddRole(application.WindowMenu)
	navigation := menu.AddSubmenu("导航")
	navigation.Add("首页").SetAccelerator("CmdOrCtrl+1").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "home")
	})
	navigation.Add("搜索").SetAccelerator("CmdOrCtrl+2").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "search")
	})
	navigation.Add("分类").SetAccelerator("CmdOrCtrl+3").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "category")
	})
	navigation.Add("我的").SetAccelerator("CmdOrCtrl+4").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "profile")
	})
	appMenu := menu.AddSubmenu("HGhub")
	appMenu.Add("插件中心").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "plugins")
	})
	appMenu.Add("设置").OnClick(func(*application.Context) {
		app.Event.Emit("hghub:navigate", "settings")
	})
	if runtime.GOOS != "darwin" {
		appMenu.AddSeparator()
		appMenu.Add("退出").OnClick(func(*application.Context) {
			window.Close()
		})
	}
	app.Menu.Set(menu)
}

func setupTray(app *application.App, window *application.WebviewWindow) {
	tray := app.SystemTray.New()
	tray.SetTooltip("HGhub")
	if icon := icons.SystrayMacTemplate; icon != nil {
		tray.SetTemplateIcon(icon)
	} else if appIcon != nil {
		tray.SetIcon(appIcon)
	}
	trayMenu := app.NewMenu()
	trayMenu.Add("显示 HGhub").OnClick(func(*application.Context) {
		window.Show()
		window.Focus()
	})
	trayMenu.Add("隐藏").OnClick(func(*application.Context) {
		window.Hide()
	})
	trayMenu.AddSeparator()
	trayMenu.Add("退出").OnClick(func(*application.Context) {
		app.Quit()
	})
	tray.SetMenu(trayMenu)
	tray.OnClick(func() {
		window.Show()
		window.Focus()
	})
}
