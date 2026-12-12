package tray

import (
	"context"
	"fmt"
	"sync"

	"fyne.io/systray"

	"syncli/internal/app"
	"syncli/internal/open"
	"syncli/internal/syncer"
	"syncli/internal/webui"
)

const maxFileSlots = 16

type fileSlot struct {
	root        *systray.MenuItem
	openDirItem *systray.MenuItem
	resolveItem *systray.MenuItem

	mu           sync.RWMutex
	localPath    string
	key          string
	visible      bool
	resolveShown bool
	lastTitle    string
}

// Run starts the OS system tray loop and blocks until Quit is clicked or ctx is canceled.
func Run(ctx context.Context, cancel context.CancelFunc, application *app.App, settingsUI *webui.Manager) {
	icons := buildIcons()

	onReady := func() {
		systray.SetIcon(icons.offline)
		systray.SetTooltip("syncli — запуск...")

		configErrItem := systray.AddMenuItem("⚠ Ошибка конфига — открыть настройки", "Открыть настройки syncli")
		configErrItem.Hide()

		slots := make([]*fileSlot, maxFileSlots)
		for i := range slots {
			root := systray.AddMenuItem("...", "")
			openDirItem := root.AddSubMenuItem("Открыть папку с файлом", "Показать файл в проводнике")
			resolveItem := root.AddSubMenuItem("Конфликт решён → отправить мою версию", "Подтвердить разрешение конфликта и отправить локальную версию на NAS")
			resolveItem.Hide()
			root.Hide()

			slot := &fileSlot{
				root:        root,
				openDirItem: openDirItem,
				resolveItem: resolveItem,
			}
			slots[i] = slot

			go func(s *fileSlot) {
				for {
					select {
					case <-ctx.Done():
						return
					case <-s.openDirItem.ClickedCh:
						s.mu.RLock()
						p := s.localPath
						s.mu.RUnlock()
						if p != "" {
							application.Logger().Info("tray: open file folder", "path", p)
							if err := open.Dir(p); err != nil {
								application.Logger().Error("tray: open file folder failed", "path", p, "err", err)
							}
						}
					case <-s.resolveItem.ClickedCh:
						s.mu.RLock()
						k := s.key
						s.mu.RUnlock()
						if k != "" {
							application.Logger().Info("tray: resolve conflict clicked", "key", k)
							application.ResolveConflict(ctx, k)
						}
					}
				}
			}(slot)
		}

		systray.AddSeparator()
		syncNowItem := systray.AddMenuItem("↻ Синхронизировать сейчас", "Запустить синхронизацию всех файлов")
		pauseItem := systray.AddMenuItem("⏸ Пауза", "Приостановить фоновую синхронизацию")
		systray.AddSeparator()
		settingsItem := systray.AddMenuItem("⚙ Настройки...", "Открыть страницу настроек в браузере")
		openCfgItem := systray.AddMenuItem("📝 Открыть config.yaml", application.ConfigPath())
		openLogItem := systray.AddMenuItem("📄 Открыть лог", application.LogPath())
		systray.AddSeparator()
		quitItem := systray.AddMenuItem("✕ Выход", "Завершить syncli")

		var (
			uiMu           sync.Mutex
			cfgErrShown    bool
			lastPaused     bool
			lastIcon       iconKind = -1
			lastTooltip    string
		)

		applySnapshot := func(snap app.Snapshot) {
			uiMu.Lock()
			defer uiMu.Unlock()

			if snap.ConfigErr != "" {
				if !cfgErrShown {
					configErrItem.SetTitle("⚠ Ошибка конфига — открыть настройки")
					configErrItem.Show()
					cfgErrShown = true
				}
			} else if cfgErrShown {
				configErrItem.Hide()
				cfgErrShown = false
			}

			if snap.Paused != lastPaused {
				if snap.Paused {
					pauseItem.SetTitle("▶ Продолжить синхронизацию")
				} else {
					pauseItem.SetTitle("⏸ Пауза")
				}
				lastPaused = snap.Paused
			}

			for i, slot := range slots {
				if i >= len(snap.Files) {
					if slot.visible {
						slot.root.Hide()
						slot.visible = false
					}
					continue
				}
				f := snap.Files[i]
				slot.mu.Lock()
				slot.localPath = f.LocalPath
				slot.key = f.Key
				slot.mu.Unlock()

				title := formatFileTitle(f)
				if !slot.visible {
					slot.root.SetTitle(title)
					slot.root.Show()
					slot.visible = true
					slot.lastTitle = title
				} else if title != slot.lastTitle {
					slot.root.SetTitle(title)
					slot.lastTitle = title
				}

				wantResolve := f.Kind == syncer.StatusConflict
				if wantResolve && !slot.resolveShown {
					slot.resolveItem.Show()
					slot.resolveShown = true
				} else if !wantResolve && slot.resolveShown {
					slot.resolveItem.Hide()
					slot.resolveShown = false
				}
			}

			kind, iconBytes, tip := overallIconAndTooltip(snap, icons)
			if kind != lastIcon {
				systray.SetIcon(iconBytes)
				lastIcon = kind
			}
			if tip != lastTooltip {
				systray.SetTooltip(tip)
				lastTooltip = tip
			}
		}

		// Start menu click loop BEFORE registering live updates so UI is immediately responsive.
		go func() {
			for {
				select {
				case <-ctx.Done():
					systray.Quit()
					return
				case <-configErrItem.ClickedCh:
					application.Logger().Info("tray: open settings (config error)")
					if settingsUI != nil {
						if err := settingsUI.Open(ctx); err != nil {
							application.Logger().Error("tray: open settings failed", "err", err)
						}
					} else if err := open.File(application.ConfigPath()); err != nil {
						application.Logger().Error("tray: open config failed", "err", err)
					}
				case <-syncNowItem.ClickedCh:
					syncNowItem.Disable()
					syncNowItem.SetTitle("⟳ Синхронизация...")
					done := application.SyncNow(ctx)
					go func() {
						<-done
						syncNowItem.SetTitle("↻ Синхронизировать сейчас")
						syncNowItem.Enable()
					}()
				case <-pauseItem.ClickedCh:
					application.TogglePause()
				case <-settingsItem.ClickedCh:
					application.Logger().Info("tray: open settings UI")
					if settingsUI != nil {
						if err := settingsUI.Open(ctx); err != nil {
							application.Logger().Error("tray: open settings UI failed", "err", err)
						}
					}
				case <-openCfgItem.ClickedCh:
					application.Logger().Info("tray: open config", "path", application.ConfigPath())
					if err := open.File(application.ConfigPath()); err != nil {
						application.Logger().Error("tray: open config failed", "err", err)
					}
				case <-openLogItem.ClickedCh:
					application.Logger().Info("tray: open log", "path", application.LogPath())
					if err := open.File(application.LogPath()); err != nil {
						application.Logger().Error("tray: open log failed", "err", err)
					}
				case <-quitItem.ClickedCh:
					application.Logger().Info("tray: quit clicked")
					if settingsUI != nil {
						settingsUI.Shutdown()
					}
					cancel()
					systray.Quit()
					return
				}
			}
		}()

		application.SetOnUpdate(applySnapshot)
	}

	onExit := func() {
		if settingsUI != nil {
			settingsUI.Shutdown()
		}
		cancel()
	}

	systray.Run(onReady, onExit)
}

func formatFileTitle(f syncer.FileStatus) string {
	var badge, detail string
	switch f.Kind {
	case syncer.StatusSynced:
		badge = "●"
		if !f.LastSync.IsZero() {
			detail = fmt.Sprintf("синхронизировано (%s)", f.LastSync.Format("15:04:05"))
		} else {
			detail = "синхронизировано"
		}
	case syncer.StatusSyncing:
		badge = "⟳"
		detail = "синхронизация..."
	case syncer.StatusOffline:
		badge = "○"
		detail = "нет связи с NAS"
	case syncer.StatusConflict:
		badge = "⚠"
		detail = "КОНФЛИКТ"
	case syncer.StatusError:
		badge = "✕"
		detail = "ошибка"
	default:
		badge = "·"
		detail = "ожидание"
	}
	return fmt.Sprintf("%s %s — %s", badge, f.Name, detail)
}

func overallIconAndTooltip(snap app.Snapshot, icons iconSet) (iconKind, []byte, string) {
	if snap.ConfigErr != "" {
		return iconAlert, icons.alert, "syncli — ошибка конфигурации"
	}
	if snap.Paused {
		return iconOffline, icons.offline, "syncli — на паузе"
	}
	if len(snap.Files) == 0 {
		return iconOffline, icons.offline, "syncli — нет файлов в конфиге"
	}

	var hasConflict, hasError, hasSyncing, hasOffline bool
	for _, f := range snap.Files {
		switch f.Kind {
		case syncer.StatusConflict:
			hasConflict = true
		case syncer.StatusError:
			hasError = true
		case syncer.StatusSyncing:
			hasSyncing = true
		case syncer.StatusOffline:
			hasOffline = true
		}
	}

	switch {
	case hasConflict:
		return iconAlert, icons.alert, "syncli — обнаружен конфликт!"
	case hasError:
		return iconAlert, icons.alert, "syncli — ошибка синхронизации"
	case hasSyncing:
		return iconSyncing, icons.syncing, "syncli — синхронизация..."
	case hasOffline:
		return iconOffline, icons.offline, "syncli — нет связи с NAS"
	default:
		return iconSynced, icons.synced, "syncli — синхронизировано"
	}
}
