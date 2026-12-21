# Hướng dẫn Chi tiết Logic & Vận hành `gemini-pc-mcp` (Bản tăng cường bảo mật)

Tài liệu này mô tả đầy đủ **kiến trúc kỹ thuật**, **logic xử lý bên trong** các module, **các lớp bảo mật đã được tăng cường**, và **hướng dẫn cài đặt – kết nối – vận hành** `gemini-pc-mcp` với Gemini Web/Mobile hoặc các MCP Client cục bộ.

---

## 1. Kiến trúc tổng thể & Luồng xử lý

```mermaid
flowchart LR
    Gemini["Gemini Web / Mobile"] -- "HTTPS + Bearer Token" --> Tunnel["Tunnel (cloudflared / tailscale / ngrok)"]
    Tunnel -- "127.0.0.1:8765" --> HostGuard["Host Allowlist + OAuth 2.1"]
    Local["Local Clients (Stdio)"] --> Policy
    HostGuard --> Policy["Policy Engine (balanced / Kill-Switch / Rate Limit / Audit)"]
    Policy --> Registry["Tool Registry (JSON Schema Validator + Meta-tools)"]
    Registry --> MCP["30 MCP Tools + 3 Resources"]
    MCP --> Win32["Windows Backend (Win32 / GDI / SendInput / Warm UIA / Overlay / Tray)"]
    MCP --> X11["Linux Backend (X11 / XTEST / EWMH / AT-SPI / Overlay)"]
    UI["Local Dashboard (127.0.0.1:8765/ui)"] -. "Pause / Revoke / Live Audit" .-> Policy
```

### Luồng đi của 1 yêu cầu điều khiển từ Gemini Web:
1. Người dùng ra lệnh trên Gemini Web/Mobile (ví dụ: `@PC Control liệt kê các cửa sổ đang mở`).
2. Máy chủ Gemini gửi yêu cầu **Streamable HTTP (`POST /mcp`)** kèm `Authorization: Bearer <token>` qua đường hầm HTTPS (**Tunnel**).
3. `allowedHostMiddleware` kiểm tra header `Host` để chống **DNS rebinding** (chỉ cho phép loopback hoặc đúng hostname của `public_url`).
4. `RequireBearerMiddleware` kiểm tra Access Token bằng **SHA-256 hash** trong `Store`, kiểm tra hạn dùng (15 phút) và audience binding theo **RFC 8707**.
5. `tools.Register` / `RegisterRaw` chặn mọi lời gọi tool qua **Policy Engine**:
   - Kiểm tra **Kill-Switch** (`paused`).
   - Kiểm tra **Profile** (`balanced` / `readonly` / `full`) và `disabled_tools`.
   - Kiểm tra **Rate Limit** (Token Bucket, mặc định 120 calls/phút).
   - Kiểm tra chi tiết đường dẫn (`CheckPath`) hoặc lệnh shell (`CheckCommand`) bên trong handler.
6. Kích hoạt **Activity Overlay** (viền phát sáng click-through quanh màn hình khi chạy tool GUI).
7. Thực thi thao tác trên OS qua tầng `platform.Platform` và ghi kết quả vào **Audit Log** (`audit.jsonl` + ring buffer 200 bản ghi cho Dashboard).

---

## 2. Logic chi tiết từng phân hệ

### 2.1. Xác thực OAuth 2.1 & Bảo vệ Endpoint (`internal/auth/`, `internal/server/`)
* **Chuẩn hỗ trợ:** RFC 9728 (`/.well-known/oauth-protected-resource`), RFC 8414 (`/.well-known/oauth-authorization-server`), RFC 7591 Dynamic Client Registration (`/oauth/register`), PKCE `S256` bắt buộc.
* **Pairing Gate:** Khi ghép nối lần đầu trên `/oauth/authorize`, người dùng phải nhập **PIN 6 chữ số** sinh ngẫu nhiên mỗi lần khởi động (hoặc `passphrase` cố định). So sánh constant-time (`crypto/subtle`), delay `500ms` mỗi lần sai, tự hủy phiên xác thực sau **5 lần sai**.
* **Lưu trữ Token:** Access token (TTL 15 phút) và Refresh token (TTL 30 ngày, **xoay vòng dùng 1 lần** qua `ConsumeRefreshToken`) chỉ lưu dạng SHA-256 hash. Trên Windows, toàn bộ file `oauth_state.dat` được mã hóa bằng **Windows DPAPI** (`CryptProtectData` gắn với Windows user hiện tại).
* **Cách ly trang quản trị:** `/ui`, `/api/status`, `/api/pause`, `/api/revoke` được bọc bởi `loopbackOnly`, từ chối mọi request có proxy header (`X-Forwarded-For`, `X-Forwarded-Host`, `X-Real-IP`, `Forwarded`, `CF-Connecting-IP`) hoặc không đi trực tiếp từ `127.0.0.1`.

### 2.2. Policy Engine & Các lớp bảo mật đã tăng cường (`internal/config/`, `internal/policy/`)
* **Profile mặc định là `balanced`** (thay vì `full`):
  * `readonly`: Ẩn hoàn toàn tool ghi/thực thi khỏi `tools/list` và từ chối mọi thao tác ghi.
  * `balanced` *(mặc định)*: Cho phép làm việc hàng ngày nhưng tự động kích hoạt 3 lá chắn:
    1. **Chặn ghi thư mục hệ thống:** Chặn ghi vào `%WINDIR%`, `%ProgramFiles%`, `%ProgramFiles(x86)%` (Windows) và `/bin`, `/boot`, `/dev`, `/etc`, `/lib`, `/lib64`, `/proc`, `/root`, `/sbin`, `/sys`, `/usr` (Linux).
    2. **Chặn thư mục nhạy cảm mặc định (`DefaultDeniedPaths()`):** Tự động khóa quyền đọc/ghi đối với `.ssh`, `.aws`, `.gnupg`, `.kube`, `.docker`, dữ liệu trình duyệt (`Chrome`, `Edge`, `Brave`, `Firefox`), trình quản lý mật khẩu (`1Password`, `KeePass`, `Bitwarden`), và chính thư mục cấu hình/token của server (`%LOCALAPPDATA%\gemini-pc-mcp`).
    3. **Chặn lệnh phá hoại & Prompt-Injection RCE (`CheckCommand`):** Áp dụng cho cả `shell_exec` lẫn `shell_session_send`, chặn các nhóm lệnh:
       - Phá ổ đĩa/phân vùng: `format`, `diskpart`, `bcdedit`, `clear-disk`, `initialize-disk`, `remove-partition`, `format-volume`, `cipher /w`, `mkfs`, `fdisk`, `parted`, `dd if=`.
       - Can thiệp Registry/Shadow Copy/Đặc quyền: `reg delete`, `reg add ...\Run|RunOnce|Services`, `schtasks /create`, `vssadmin delete shadows`, `wmic shadowcopy delete`, `takeown`/`icacls /grant|/setowner`, `net user`, `net localgroup administrators`.
       - Xóa đệ quy diện rộng: `rm -rf /`, `rm -rf ~`, `rm -rf $HOME`, `rm -rf *`, `rmdir /s /q C:\`, `del /f /s /q C:\`, `Remove-Item -Recurse` vào thư mục hệ thống/Users/gốc ổ đĩa.
       - Thực thi mã tải từ mạng / mã hóa: `iex`, `Invoke-Expression`, `DownloadString`, `DownloadFile`, `curl|sh`, `wget|bash`, `powershell -EncodedCommand`.
       - Tắt bảo vệ OS / Tắt nguồn: `Set-MpPreference`, `netsh advfirewall ... state off`, `sc stop/delete windefend`, `shutdown`, `Stop-Computer`, `Restart-Computer`, `poweroff`, `reboot`.
  * `full`: Mở toàn quyền (chỉ bật thủ công qua `--profile full` khi thực sự cần).
* **Chuẩn hóa đường dẫn chống vượt rào:** `normalizePath` tự động mở rộng biến môi trường Windows (`%USERPROFILE%`, `%LOCALAPPDATA%`,...) và `~/`, sau đó resolve toàn bộ symlink (kể cả đường dẫn chưa tồn tại) trước khi so khớp `allowed_paths` / `denied_paths`.

### 2.3. Hệ thống 30 MCP Tools + 3 Resources (`pkg/tools/`)
Mọi tool đều đi qua `Registry` trung tâm có sẵn bộ validate **JSON Schema** bằng reflection:

| Nhóm | Tools | Logic & Tối ưu chính |
|---|---|---|
| **Batch (Meta)** | `batch_read`, `batch` | Gộp tối đa 20 lời gọi trong 1 request để giảm độ trễ. `batch_read` chỉ chấp nhận tool `ReadOnlyHint: true` (không bật prompt xin quyền ghi). Cấm lồng nhau. |
| **Screen & GUI** | `screen_info`, `screen_capture`, `ui_inspect`, `ui_click`, `mouse_action`, `keyboard_action`, `gui_batch` | `screen_capture` hỗ trợ chụp 1 màn hình/cửa sổ/vùng crop, resize JPEG và tùy chọn `ocr: true` (Tesseract). `mouse_action` hỗ trợ `coord_space: "screenshot"` tự quy đổi về tọa độ vật lý. `gui_batch` chạy chuỗi click/type/wait và tùy chọn `capture_after: true`. |
| **Shell & Process** | `shell_exec`, `shell_session_start`, `shell_session_send`, `shell_session_close`, `process_list`, `process_kill` | `shell_exec` timeout tối đa 600s, tự cắt output lớn ra file tạm. Interactive session giữ nguyên `cwd`/biến môi trường và giới hạn buffer 512KB chống OOM. |
| **Filesystem** | `fs_read`, `fs_write`, `fs_edit`, `fs_list`, `fs_search`, `fs_manage` | `fs_read` trả ảnh `.png`/`.jpg`/`.webp`/`.gif` (<= 4MB) trực tiếp dạng MCP `ImageContent`. `fs_manage` xóa mặc định đưa vào Recycle Bin/Trash. |
| **Windows & System** | `window_list`, `window_manage`, `app_launch`, `system_info`, `clipboard_get`, `clipboard_set`, `notify`, `media_control`, `system_power` | Quản lý cửa sổ, mở app/URL, điều khiển media/âm lượng/độ sáng, khóa màn hình. Gọi `notify` sẽ tự ẩn Activity Overlay ngay lập tức. |

* **3 Read-only MCP Resources:** `host://system/summary`, `host://windows/open`, `host://clipboard/text`.

### 2.4. Tầng Platform thuần Go (`CGO_ENABLED=0`)
* **Windows (`internal/platform/*_windows.go`, `internal/overlay/overlay_windows.go`, `internal/tray/tray_windows.go`):**
  * Gọi trực tiếp Win32 DLL (`user32`, `gdi32`, `shcore`, `shell32`, `powrprof`).
  * **Warm UIA Worker:** Duy trì sẵn 1 tiến trình PowerShell + `.NET UIAutomationClient` chạy nền dùng `CacheRequest + FindAll` để tránh độ trễ khởi động CLR (~1.2s), rút thời gian quét cây UI xuống ~50ms.
  * **Overlay & Tray:** Cửa sổ click-through (`WS_EX_TOPMOST | WS_EX_TRANSPARENT | WS_EX_LAYERED | WS_EX_NOACTIVATE`), hỗ trợ `WDA_EXCLUDEFROMCAPTURE` để ẩn viền khỏi ảnh chụp màn hình; biểu tượng khay hệ thống dùng `Shell_NotifyIconW` (bật mặc định) giúp bấm **Pause** tức thì.
* **Linux/X11 (`*_linux.go`):** Dùng `xgb` (X11), `XTEST`, `EWMH`, `AT-SPI` qua D-Bus (`godbus/dbus/v5`) với worker pool 8 luồng. Wayland và Linux tray chưa hỗ trợ.

### 2.5. Tunnel Manager (`internal/tunnel/tunnel.go`)
Tự động tìm binary trong `PATH` hoặc ngay thư mục chứa `gemini-pc-mcp.exe`, khởi chạy tiến trình con và bắt URL HTTPS:
* **`cloudflared`:** Chạy Quick Tunnel (`*.trycloudflare.com`), không cần tài khoản, URL đổi mỗi lần khởi động lại.
* **`tailscale`:** Chạy `tailscale funnel`, cần tài khoản Tailscale miễn phí, **URL cố định vĩnh viễn** (`*.ts.net`).
* **`ngrok`:** Chạy `ngrok http`, hỗ trợ static domain và fallback poll API cục bộ `127.0.0.1:4040`.

---

## 3. Hướng dẫn Cài đặt & Sử dụng (Windows)

### Bước 1: Yêu cầu & Build từ mã nguồn
Cần cài **Go 1.27+** (và **Git** nếu muốn pull/push mã nguồn):
```powershell
git clone https://github.com/gackiem2729/gemini-pc-mcp.git
cd gemini-pc-mcp

# Chạy kiểm tra tĩnh & toàn bộ unit test
go vet ./...
go test ./...

# Build file thực thi duy nhất
go build -ldflags="-s -w" -o bin\gemini-pc-mcp.exe .\cmd\gemini-pc-mcp
```

### Bước 2: Tạo cấu hình & Chẩn đoán môi trường
```powershell
# Tạo file cấu hình mặc định tại %LOCALAPPDATA%\gemini-pc-mcp\config.yaml
.\bin\gemini-pc-mcp.exe init

# Kiểm tra hệ thống, shell, config và OAuth store
.\bin\gemini-pc-mcp.exe doctor
```
Bạn có thể mở `%LOCALAPPDATA%\gemini-pc-mcp\config.yaml` để tùy chỉnh thêm `denied_paths`, `allowed_paths`, hoặc `disabled_tools` (ví dụ tắt `shell_exec` nếu chỉ cần đọc file/xem màn hình).

### Bước 3: Chọn Tunnel & Khởi chạy Server

#### Cách A — Dùng thử nhanh không cần tài khoản (`cloudflared`)
1. Tải `cloudflared-windows-amd64.exe` từ [Cloudflare Releases](https://github.com/cloudflare/cloudflared/releases/latest) và đặt tên là `bin\cloudflared.exe` ngay cạnh `bin\gemini-pc-mcp.exe`.
2. Khởi chạy:
   ```powershell
   .\bin\gemini-pc-mcp.exe start --tunnel cloudflared
   ```

#### Cách B — Dùng ổn định lâu dài với URL cố định (`tailscale`, khuyên dùng)
1. Cài [Tailscale](https://tailscale.com/download), đăng nhập bằng tài khoản Google và bật Funnel (nếu lần đầu chưa bật, terminal sẽ in link kích hoạt 1 chạm).
2. Khởi chạy:
   ```powershell
   .\bin\gemini-pc-mcp.exe start --tunnel tailscale
   ```

#### Cách C — Dùng cục bộ không cần Tunnel (Gemini CLI / Claude Desktop / Cursor)
Thêm vào cấu hình MCP client (không cần OAuth, không mở cổng mạng):
```json
{
  "mcpServers": {
    "pc-control": {
      "command": "D:\\path\\to\\gemini-pc-mcp\\bin\\gemini-pc-mcp.exe",
      "args": ["start", "--transport", "stdio"]
    }
  }
}
```

### Bước 4: Ghép nối với Gemini Web / Mobile
1. Khi server chạy, copy **Public MCP URL** (kết thúc bằng `/mcp`) và ghi nhớ **Pairing PIN** 6 số.
2. Mở [gemini.google.com](https://gemini.google.com) → **Settings → Connected Apps → Custom apps → Add a custom app**.
3. Dán **Public MCP URL** → **để trống** các ô *Client ID / Client Secret* (Advanced OAuth) → bấm **Next**.
4. Nhập **Pairing PIN** trên trang xác thực → bấm **Approve Access** → **Connect**.
5. (Tùy chọn) Thêm file [skills/pc-control/SKILL.md](../skills/pc-control/SKILL.md) vào mục **Gemini → Skills** để tối ưu tốc độ và tuân thủ quy tắc an toàn.

### Bước 5: Quy tắc vận hành an toàn hàng ngày
* **Không bật "Always Allow" trên Gemini:** Luôn chọn **Allow once (Cho phép lần này)** cho các tool ghi file, chạy lệnh shell, điều khiển GUI, đặc biệt là `batch`.
* **Dùng xong là Pause/Tắt:** Mở Dashboard cục bộ tại `http://127.0.0.1:8765/ui` hoặc chuột phải biểu tượng dưới khay hệ thống chọn **Pause**, hoặc nhấn `Ctrl+C` trong terminal để dừng ngay lập tức.
* **Thu hồi khẩn cấp:** Nếu nghi ngờ lộ phiên đăng nhập hoặc thiết bị khác đang truy cập, chạy ngay:
  ```powershell
  .\bin\gemini-pc-mcp.exe revoke
  ```

---

## 4. Xử lý sự cố thường gặp (Troubleshooting)

| Hiện tượng / Log | Nguyên nhân | Cách khắc phục |
|---|---|---|
| `GET /oauth/authorize -> 400` (không có `POST /oauth/register`) | Dùng lại Custom App cũ trên Gemini có `client_id` không tồn tại hoặc tự điền sai Client ID | Xóa Custom App cũ trên Gemini, bấm **Add a custom app** tạo mới và để trống phần Advanced OAuth. |
| `bind: Only one usage of each socket address` trên cổng `8765` | Đã có một tiến trình `gemini-pc-mcp` khác đang chạy ngầm | Tắt tiến trình cũ (qua Tray hoặc Task Manager) hoặc chạy tạm ở cổng khác bằng `--port 8766`. |
| `GET /mcp -> 405` trong log | Bình thường — server chạy chế độ Stateless HTTP nên không dùng SSE GET | Không cần xử lý; miễn thấy `POST /mcp -> 200` là kết nối khỏe. |
| Khởi động lại máy thì Gemini mất kết nối khi dùng `cloudflared` | `cloudflared` Quick Tunnel đổi URL mới mỗi lần khởi động lại | Cập nhật URL mới trên Gemini, hoặc chuyển sang `--tunnel tailscale` để có URL cố định. |
| `path is not permitted under the active policy` | AI cố truy cập thư mục trong `denied_paths` hoặc ghi vào thư mục hệ thống | Đây là cơ chế bảo vệ hoạt động đúng; chỉ sửa `config.yaml` nếu bạn thực sự chủ đích cho phép. |
