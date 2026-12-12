package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"syncli/internal/app"
	"syncli/internal/autostart"
	"syncli/internal/config"
	"syncli/internal/logging"
	"syncli/internal/state"
	"syncli/internal/syncer"
	"syncli/internal/tray"
	"syncli/internal/webdav"
	"syncli/internal/webui"
)

var version = "0.1.0"

func main() {
	var (
		configFlag string
		headless   bool
	)

	fs := flag.NewFlagSet("syncli", flag.ContinueOnError)
	fs.StringVar(&configFlag, "config", "", "path to config.yaml")
	fs.BoolVar(&headless, "headless", false, "run background sync without system tray")
	fs.Usage = printUsage

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}

	customConfig := strings.TrimSpace(configFlag) != ""
	configPath := configFlag
	if !customConfig {
		def, err := config.DefaultPath()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		configPath = def
	}

	args := fs.Args()
	cmd := "run"
	if len(args) > 0 {
		cmd = strings.ToLower(args[0])
	}

	switch cmd {
	case "run":
		os.Exit(runDaemon(configPath, customConfig, headless))
	case "init":
		os.Exit(runInit(configPath))
	case "check":
		os.Exit(runCheck(configPath))
	case "sync":
		os.Exit(runSyncOnce(configPath))
	case "autostart":
		os.Exit(runAutostart(args[1:], configPath, customConfig))
	case "version", "-v", "--version":
		fmt.Printf("syncli %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	case "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage()
		os.Exit(2)
	}
}

func printUsage() {
	fmt.Printf(`syncli %s — безопасная фоновая WebDAV-синхронизация файлов (KeePassXC)

Использование:
  syncli [флаги] [команда]

Команды:
  (по умолчанию)   Запустить фоновую синхронизацию с иконкой в трее
  init             Создать шаблон config.yaml в стандартной папке ОС
  check            Проверить конфиг, соединение с WebDAV и доступность файлов
  sync             Выполнить разовую синхронизацию всех файлов и выйти
  autostart        Управление автозапуском (enable | disable | status)
  version          Показать версию

Флаги:
  --config <путь>  Путь к config.yaml (по умолчанию стандартная папка ОС)
  --headless       Запустить без иконки в трее (вывод в консоль и лог)
`, version)
}

func runInit(configPath string) int {
	if err := config.WriteTemplate(configPath); err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
		return 1
	}
	fmt.Printf("Создан шаблон конфигурации: %s\n", configPath)
	fmt.Println("Отредактируйте URL, логин, пароль и пути к файлам, затем проверьте командой: syncli check")
	return 0
}

func runCheck(configPath string) int {
	fmt.Printf("Конфиг: %s\n", configPath)
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ Ошибка конфига: %v\n", err)
		return 1
	}
	fmt.Println("✓ Конфиг валиден")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	hasErr := false
	clients := make(map[string]*webdav.Client, len(cfg.Remotes))
	for name, r := range cfg.Remotes {
		cl, err := webdav.NewClient(r.URL, r.Username, r.Password, r.InsecureTLS)
		if err != nil {
			fmt.Fprintf(os.Stderr, "✗ Remote %q: %v\n", name, err)
			hasErr = true
			continue
		}
		if err := cl.CheckConnection(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "✗ Remote %q (%s): %v\n", name, r.URL, err)
			hasErr = true
			continue
		}
		fmt.Printf("✓ Remote %q (%s): подключение OK\n", name, r.URL)
		clients[name] = cl
	}

	for _, f := range cfg.Files {
		cl := clients[f.Remote]
		if cl == nil {
			continue
		}
		meta, err := cl.Stat(ctx, f.RemotePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "✗ Файл %q (%s): %v\n", f.Name, f.RemotePath, err)
			hasErr = true
			continue
		}
		remoteInfo := "отсутствует на NAS (будет загружен с локального)"
		if meta.Exists {
			remoteInfo = fmt.Sprintf("найден на NAS (size=%d, etag=%s)", meta.Size, meta.ETag)
		}
		localInfo := "отсутствует локально (будет скачан с NAS)"
		if info, err := os.Stat(f.LocalPath); err == nil {
			localInfo = fmt.Sprintf("найден локально (size=%d)", info.Size())
		}
		fmt.Printf("✓ Файл %q:\n    NAS:      %s — %s\n    Локально: %s — %s\n",
			f.Name, f.RemotePath, remoteInfo, f.LocalPath, localInfo)
	}

	if hasErr {
		return 1
	}
	return 0
}

func runSyncOnce(configPath string) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка конфига: %v\n", err)
		return 1
	}
	store, err := state.Load(config.StatePath(configPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка state: %v\n", err)
		return 1
	}
	logger, closeLog, err := logging.Setup(config.LogPath(configPath), true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка логгера: %v\n", err)
		return 1
	}
	defer closeLog()

	eng, err := syncer.NewEngine(cfg, store, config.BackupDir(configPath), logger, syncer.Callbacks{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка инициализации: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := eng.SyncAll(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Синхронизация завершилась с ошибками: %v\n", err)
		return 1
	}

	for _, st := range eng.Statuses() {
		fmt.Printf("[%s] %s — %s\n", st.Kind, st.Name, st.Message)
	}
	return 0
}

func runAutostart(subArgs []string, configPath string, customConfig bool) int {
	action := "status"
	if len(subArgs) > 0 {
		action = strings.ToLower(subArgs[0])
	}

	switch action {
	case "enable":
		info, err := autostart.Enable(configPath, customConfig)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка включения автозапуска: %v\n", err)
			return 1
		}
		fmt.Printf("✓ Автозапуск включён\n  Расположение: %s\n  Команда:      %s\n", info.Detail, info.Target)
		return 0
	case "disable":
		if err := autostart.Disable(); err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка отключения автозапуска: %v\n", err)
			return 1
		}
		fmt.Println("✓ Автозапуск отключён")
		return 0
	case "status":
		info, err := autostart.Status()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Ошибка проверки автозапуска: %v\n", err)
			return 1
		}
		if info.Enabled {
			fmt.Printf("Автозапуск: ВКЛЮЧЁН\n  Расположение: %s\n  Команда:      %s\n", info.Detail, info.Target)
		} else {
			fmt.Printf("Автозапуск: выключен (%s)\n", info.Detail)
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Использование: syncli autostart [enable|disable|status]\n")
		return 2
	}
}

func runDaemon(configPath string, customConfig, headless bool) int {
	lock, err := app.AcquireLock(config.LockPath(configPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка: %v\n", err)
		return 1
	}
	defer lock.Release()

	logger, closeLog, err := logging.Setup(config.LogPath(configPath), headless)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Ошибка логгера: %v\n", err)
		return 1
	}
	defer closeLog()

	store, err := state.Load(config.StatePath(configPath))
	if err != nil {
		logger.Error("failed to load state", "err", err)
		return 1
	}

	application := app.New(configPath, store, logger)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if headless {
		logger.Info("starting syncli in headless mode", "config", configPath, "version", version)
		_ = application.Run(ctx)
		logger.Info("syncli stopped")
		return 0
	}

	settingsUI := webui.NewManager(application, customConfig)
	defer settingsUI.Shutdown()

	logger.Info("starting syncli with system tray", "config", configPath, "version", version)
	go func() {
		_ = application.Run(ctx)
	}()

	tray.Run(ctx, cancel, application, settingsUI)
	logger.Info("syncli stopped")
	return 0
}
