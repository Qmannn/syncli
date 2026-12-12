# План реализации `syncli`

Лёгкая кроссплатформенная фоновая утилита на Go для безопасной двусторонней синхронизации отдельных файлов (в первую очередь `.kdbx` баз KeePassXC) с WebDAV-сервером (Synology NAS).

## Цели и требования

- **Локальный файл — источник работы:** KeePassXC всегда открывает локальный файл, работает мгновенно и полностью офлайн.
- **Кроссплатформенность:** Windows (`windows/amd64`) и Linux/Kubuntu (`linux/amd64`), сборка с `CGO_ENABLED=0` прямо с Windows.
- **Безопасность данных:**
  - Атомарная запись при скачивании (`tmp` → `rename` с retry на случай краткой блокировки файла на Windows).
  - Корректная работа с Safe Save в KeePassXC (watcher на родительскую директорию + debounce + проверка SHA-256).
  - Детекция конфликтов на основе `state.json` (`local_sha256`, `remote_etag` / `remote_last_modified`).
  - При конфликте — сохранение удалённой копии рядом как `<name>.conflict-<YYYYMMDD-HHMMSS><ext>`, пауза авто-пуша до удаления `.conflict`-файла (или подтверждения в трее) и системное уведомление.
  - Хранение последних `N` локальных бэкапов перед перезаписью локального файла.
  - Оптимистическая блокировка `If-Match` при загрузке (`PUT`) на WebDAV.
- **Конфигурация без сложного GUI:** единый YAML-файл (`config.yaml`), открывается из трея в редакторе по умолчанию и автоматически перечитывается при изменении.
- **Прозрачный автозапуск:** команда `syncli autostart enable|disable|status` под Windows (реестр `HKCU\...\Run`) и Kubuntu (`~/.config/autostart/syncli.desktop`).

---

## Конфигурация

Расположение по умолчанию (переопределяется флагом `--config`):
- Windows: `%APPDATA%\syncli\config.yaml`
- Linux: `~/.config/syncli/config.yaml`

Пример `config.yaml`:
```yaml
poll_interval: 60s
debounce: 2s
backups_keep: 5

remotes:
  nas:
    url: "https://my-nas.synology.me:5006"
    username: "webdav-user"
    password: "secret"
    insecure_tls: false

files:
  - name: "KeePass"
    remote: "nas"
    remote_path: "/keepass/passwords.kdbx"
    local_path: "D:/Sync/passwords.kdbx"
```

---

## Архитектура проекта

```text
syncli/
├── cmd/syncli/
│   └── main.go                  # Точка входа, парсинг CLI-команд и флагов
├── internal/
│   ├── app/
│   │   ├── app.go               # Координатор: конфиг-вотчер, движок, статус, колбэки для UI
│   │   └── lock.go              # Single-instance lock (защита от двойного запуска)
│   ├── autostart/
│   │   ├── autostart.go         # Интерфейс enable/disable/status
│   │   ├── autostart_windows.go # HKCU\Software\Microsoft\Windows\CurrentVersion\Run
│   │   └── autostart_linux.go   # ~/.config/autostart/syncli.desktop
│   ├── config/
│   │   └── config.go            # Загрузка, валидация, шаблон init, дефолтные пути ОС
│   ├── logging/
│   │   └── logging.go           # Логгер в файл (с ограничением размера) + опционально stdout
│   ├── notify/
│   │   ├── notify_windows.go    # Уведомления Windows (PowerShell toast/balloon)
│   │   └── notify_linux.go      # Уведомления Linux (notify-send / D-Bus)
│   ├── open/
│   │   └── open.go              # Открытие файла/папки в ОС (explorer / xdg-open)
│   ├── state/
│   │   └── state.go             # Персистентный state.json (атомарное сохранение)
│   ├── syncer/
│   │   ├── engine.go            # Движок синхронизации (3-way check, backup, conflict, watch, poll)
│   │   ├── fsutil.go            # SHA-256, атомарная запись с retry, бэкапы
│   │   └── engine_test.go       # Unit и интеграционные тесты против mock WebDAV-сервера
│   ├── tray/
│   │   ├── tray.go              # Системный трей (fyne.io/systray), меню, динамические статусы
│   │   └── icons.go             # Программно сгенерированные иконки (ICO/PNG) для статусов
│   └── webdav/
│       ├── client.go            # Клиент WebDAV на net/http (HEAD/PROPFIND, GET, PUT, If-Match)
│       └── client_test.go       # Тесты клиента WebDAV
├── scripts/
│   └── build.ps1                # Сборка syncli.exe, syncliw.exe и syncli-linux-amd64
├── PLAN.md
└── README.md
```

---

## Логика синхронизации (3-way check)

Для каждого файла хранится состояние в `state.json`:
- `local_sha256` — хеш локального файла после последней синхронизации.
- `remote_etag` — `ETag` (или fallback на `Last-Modified` + `Content-Length`), полученный с сервера.
- `conflict_file` — путь к текущему `.conflict`-файлу (если конфликт активен).
- `conflict_remote_etag` — `ETag` удалённой версии, сохранённой в `.conflict`-файл.

### Сценарии:
1. **Первый запуск (нет записи в `state.json`):**
   - Есть только удалённый → скачать локально, записать state.
   - Есть только локальный → загрузить на WebDAV, записать state.
   - Есть оба → скачать во временный файл, сравнить SHA-256. Если совпали — записать state. Если отличаются — создать `.conflict`-файл с удалённой версией, ничего не перезаписывать.
2. **Обычная синхронизация:**
   - Ничего не изменилось (`local_sha == state.local_sha` и `remote_etag == state.remote_etag`) → no-op.
   - Изменился только локальный → `PUT` с `If-Match: state.remote_etag`. Если сервер вернул `412 Precondition Failed` → перепроверяем и обрабатываем как конфликт.
   - Изменился только удалённый → бэкапим текущий локальный файл, скачиваем в `.tmp` рядом, атомарно переименовываем поверх локального, обновляем state.
   - Изменились оба → скачиваем удалённый как `<name>.conflict-<ts><ext>`, фиксируем `conflict_file` и `conflict_remote_etag`, ставим авто-пуш файла на паузу, отправляем уведомление.
3. **Разрешение конфликта:**
   - Пока `conflict_file` существует на диске — файл в статусе `Conflict`, авто-пуш не выполняется.
   - Пользователь делает Merge в KeePassXC, сохраняет и удаляет `.conflict`-файл (или нажимает «Конфликт решён → отправить мою версию» в трее).
   - При следующей проверке `syncli` видит, что конфликт снят, проверяет, что `remote_etag == conflict_remote_etag` (не прилетела ли третья правка), и заливает объединённый локальный файл на WebDAV.
4. **Офлайн / сетевые ошибки:**
   - При недоступности NAS файл переходит в статус `Offline` (серая/жёлтая иконка), без спама уведомлениями. Как только сеть появляется — синхронизация автоматически догоняет изменения.

---

## CLI-интерфейс

- `syncli` — запуск в фоне с иконкой в трее.
- `syncli --headless` — запуск в фоне без трея (вывод в консоль/лог).
- `syncli init` — создать шаблон `config.yaml` (без перезаписи существующего).
- `syncli check` — проверить конфиг, соединение с WebDAV и наличие удалённых файлов.
- `syncli sync` — выполнить разовую синхронизацию всех файлов и выйти.
- `syncli autostart enable | disable | status` — управление автозапуском в ОС.
- `syncli version` — версия и платформа.

## Сборка

- `dist/syncli.exe` — Windows CLI (с консолью, удобно для `init`/`check`/`sync`/`autostart`).
- `dist/syncliw.exe` — Windows GUI (`-H windowsgui`, без чёрного окна консоли — используется для трея и автозапуска).
- `dist/syncli-linux-amd64` — Linux/Kubuntu (единый бинарник для CLI и трея).
