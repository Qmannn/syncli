# syncli

Лёгкая кроссплатформенная фоновая утилита на Go для безопасной двусторонней синхронизации отдельных файлов (в первую очередь `.kdbx` баз **KeePassXC**) с WebDAV-сервером (например, **Synology NAS**).

## Зачем это нужно

- **KeePassXC всегда открывает локальный файл** — мгновенный запуск и 100% работа в офлайне, даже если NAS временно недоступен.
- **Фоновая синхронизация** — сохранение в KeePassXC (включая Safe Save через временный файл и `rename`) автоматически отправляется на WebDAV, а правки с телефона (Keepass2Android) или другого ПК подтягиваются в фоне и атомарно заменяют локальный файл.
- **Безопасная работа с конфликтами** — если база изменилась и локально, и на NAS, `syncli` ничего не затирает: сохраняет удалённую версию рядом как `<name>.conflict-<дата>.kdbx`, ставит авто-отправку на паузу и присылает системное уведомление.
- **Локальные бэкапы** — перед каждой перезаписью локального файла сохраняются последние `N` копий (по умолчанию 5).
- **Системный трей и веб-настройки** — наглядный статус (Windows и Kubuntu / KDE Plasma), встроенная локальная страница настроек (поднимается только по клику и сама выключается при простое), проверка WebDAV-подключения, тумблер автозапуска и выбор файлов через диалог ОС.

---

## Быстрый старт

### 1. Установка

> **Go на целевой машине не нужен:** `syncli` собирается в один статический бинарник без внешних зависимостей. Можно собрать бинарники под Windows и Linux на одной машине (`.\scripts\build.ps1`) и просто перенести готовый файл на другой компьютер. Если нужно собрать прямо на машине без Go — см. раздел [Сборка из исходников](#сборка-из-исходников).

#### Windows
Скопируйте оба файла из папки `dist/` в удобный постоянный каталог (например, `C:\Tools\syncli\`):
- `syncli.exe` — консольная версия для команд `init`, `check`, `sync`, `autostart`.
- `syncliw.exe` — версия для трея и автозапуска (без чёрного окна консоли).

#### Kubuntu / Linux (`amd64`)
Скопируйте бинарник и дайте права на запуск:
```bash
mkdir -p ~/.local/bin
cp dist/syncli-linux-amd64 ~/.local/bin/syncli
chmod +x ~/.local/bin/syncli
```

### 2. Создание и редактирование конфигурации

Конфигурацию можно настроить **двумя способами** (оба работают с одним и тем же файлом `config.yaml`):
- **Через встроенный интерфейс настроек:** запустите `syncliw.exe` (Windows) или `syncli` (Linux) и выберите в трее **⚙ Настройки…** — откроется локальная страница (`127.0.0.1`), где можно добавить WebDAV-серверы, проверить подключение, выбрать локальные файлы кнопкой **«Обзор…»** и включить автозапуск. Локальный сервер запускается только когда открыты настройки и автоматически останавливается через 15 минут простоя.
- **Вручную через CLI и редактор:** выполните `syncli init` и отредактируйте `config.yaml`.

```bash
syncli init
```

Команда создаст шаблон `config.yaml`:
- **Windows:** `%APPDATA%\syncli\config.yaml`
- **Linux:** `~/.config/syncli/config.yaml`

Пример `config.yaml`:
```yaml
poll_interval: 60s        # как часто проверять изменения на NAS
debounce: 2s              # пауза после локального сохранения (под safe-save KeePassXC)
backups_keep: 5           # сколько локальных бэкапов хранить перед перезаписью (0 = выключить)

remotes:
  nas:
    url: "https://my-nas.synology.me:5006"
    username: "webdav-user"
    password: "your-password"
    insecure_tls: false   # true — только если используете самоподписанный сертификат

files:
  - name: "KeePass"
    remote: "nas"
    remote_path: "/keepass/passwords.kdbx"
    local_path: "D:/Sync/passwords.kdbx"    # на Linux, например: "~/Sync/passwords.kdbx"
```

> После редактирования `config.yaml` во время работы `syncli` просто сохраните файл — утилита автоматически перечитает настройки.

### 3. Проверка подключения

```bash
syncli check
```

Убедитесь, что подключение к Synology WebDAV и пути к файлам прошли проверку (`✓`).

При первом запуске можно сделать разовую синхронизацию вручную:
```bash
syncli sync
```

### 4. Включение автозапуска

```bash
syncli autostart enable
```

Что делает команда:
- **Windows:** добавляет запись `syncli` в `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` (автоматически выбирает `syncliw.exe`, если он лежит рядом с `syncli.exe`, без прав администратора).
- **Kubuntu / Linux:** создаёт файл `~/.config/autostart/syncli.desktop` (KDE Plasma подхватывает его автоматически при входе в сессию).

Проверить или выключить автозапуск:
```bash
syncli autostart status
syncli autostart disable
```

Если вы используете нестандартный путь к конфигу, передайте его перед командой:
```bash
syncli --config "D:\my\config.yaml" autostart enable
```

---

## Рекомендуемая настройка KeePassXC

В KeePassXC откройте **Инструменты → Настройки → Общие → Управление файлами** и убедитесь, что включены:
- **Безопасное сохранение (Safe Save)** — `syncli` рассчитан именно на этот режим.
- **Автоматически перезагружать базу данных при изменении на диске** — чтобы KeePassXC сам подхватывал свежую версию, которую `syncli` скачал с NAS.

---

## Что делать при конфликте

Если вы одновременно изменили базу на телефоне и на ПК (например, пока не было интернета):

1. Иконка `syncli` станет красной и придёт уведомление.
2. Рядом с вашей базой появится файл `passwords.conflict-YYYYMMDD-HHMMSS.kdbx` (версия с NAS), а авто-отправка этого файла встанет на паузу.
3. В KeePassXC откройте вашу основную базу и нажмите **База данных → Объединить с базой данных** (*Database → Merge from database*), выберите `.conflict`-файл.
   - Все новые и разные изменённые записи объединятся автоматически; если правилась одна и та же запись — старая версия сохранится во вкладке **История** (*History*) этой записи.
4. Сохраните базу (`Ctrl+S`) и **удалите `.conflict`-файл** (либо выберите в меню трея **«Конфликт решён → отправить мою версию»**).
5. `syncli` увидит, что конфликт разрешён, и отправит объединённую базу на NAS.

---

## Команды CLI

| Команда | Описание |
| --- | --- |
| `syncli` | Запуск в фоне с иконкой в трее (на Windows лучше запускать `syncliw.exe`) |
| `syncli --headless` | Запуск в фоне без иконки в трее (логи также выводятся в консоль) |
| `syncli init` | Создать шаблон `config.yaml` |
| `syncli check` | Проверить конфиг, доступность WebDAV и файлов |
| `syncli sync` | Однократная синхронизация всех файлов и выход |
| `syncli autostart enable\|disable\|status` | Управление автозапуском ОС |
| `syncli version` | Показать версию и платформу |

Служебные файлы (`state.json`, `syncli.log`, `backups/`, `syncli.lock`) хранятся рядом с `config.yaml`.

---

## Сборка из исходников

Если вы запускаете уже собранный бинарник из `dist/`, устанавливать Go **не нужно**. Go требуется только для сборки из исходников (актуальная версия с [go.dev/dl](https://go.dev/dl/)).

### Если на машине нет Go

#### Windows

**Вариант 1 — через `winget` (потребует UAC / права администратора):**
```powershell
winget install --id GoLang.Go --exact
```
После установки откройте новое окно терминала и проверьте `go version`.

**Вариант 2 — без прав администратора (портативный архив в `%LOCALAPPDATA%\Programs\go`):**
```powershell
$rel = (Invoke-RestMethod 'https://go.dev/dl/?mode=json')[0]
$f = $rel.files | Where-Object { $_.os -eq 'windows' -and $_.arch -eq 'amd64' -and $_.kind -eq 'archive' } | Select-Object -First 1
$zip = Join-Path $env:TEMP $f.filename
Invoke-WebRequest "https://go.dev/dl/$($f.filename)" -OutFile $zip
New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\Programs" | Out-Null
Remove-Item -Recurse -Force "$env:LOCALAPPDATA\Programs\go" -ErrorAction SilentlyContinue
Expand-Archive $zip -DestinationPath "$env:LOCALAPPDATA\Programs" -Force
Remove-Item $zip
$goBin = "$env:LOCALAPPDATA\Programs\go\bin"
[Environment]::SetEnvironmentVariable('Path', "$([Environment]::GetEnvironmentVariable('Path','User'));$goBin", 'User')
$env:Path = "$goBin;$env:Path"
go version
```

#### Linux / Kubuntu

В репозиториях `apt` часто лежит устаревшая версия Go, поэтому лучше поставить свежий официальный архив (права `sudo` не требуются):

```bash
GO_VER=$(curl -s 'https://go.dev/VERSION?m=text' | head -n1)
curl -fLO "https://go.dev/dl/${GO_VER}.linux-amd64.tar.gz"
rm -rf ~/.local/go
mkdir -p ~/.local
tar -C ~/.local -xzf "${GO_VER}.linux-amd64.tar.gz"
rm -f "${GO_VER}.linux-amd64.tar.gz"

echo 'export PATH="$HOME/.local/go/bin:$HOME/.local/bin:$PATH"' >> ~/.bashrc
export PATH="$HOME/.local/go/bin:$HOME/.local/bin:$PATH"
go version
```

*(Если используете `zsh` вместо `bash`, добавьте строку `export PATH=...` в `~/.zshrc`.)*

---

### Сборка на Windows (сразу под Windows и Linux)

Скрипт собирает все три бинарника с `CGO_ENABLED=0` прямо из Windows:

```powershell
.\scripts\build.ps1
```

Готовые бинарники появятся в `dist/`:
- `dist/syncli.exe`
- `dist/syncliw.exe`
- `dist/syncli-linux-amd64`

### Сборка на Linux / Kubuntu

```bash
mkdir -p ~/.local/bin
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o ~/.local/bin/syncli ./cmd/syncli
```

При желании из Linux точно так же можно кросс-собрать бинарники под Windows:
```bash
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/syncli.exe ./cmd/syncli
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w -H windowsgui" -o dist/syncliw.exe ./cmd/syncli
```

### Запуск тестов

```bash
go test -v ./...
```
