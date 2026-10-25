# AI WhatsApp Gateway

Gateway WhatsApp transport-only untuk menghubungkan WhatsApp ke backend HTTP seperti n8n atau Hermes menggunakan `@whiskeysockets/baileys`.

```text
WhatsApp → Baileys socket gateway → BACKEND_URL → n8n/Hermes → WhatsApp reply
```

Gateway menangani routing, redaction, quoted context, duplicate message, mention, dan delay response. Gateway tidak menyimpan DB atau menjalankan logic AI.

## Requirements

- Node.js 22+
- pnpm 9+
- WhatsApp account untuk QR login

## Quick start lokal

```bash
pnpm install
copy .env.example .env
```

PowerShell:

```powershell
Copy-Item .env.example .env
$env:HERMES_URL="http://localhost:8642/v1/chat/completions"
pnpm start
```

Linux/macOS:

```bash
cp .env.example .env
set -a; source .env; set +a
pnpm start
```

Scan QR yang tampil di terminal. Session tersimpan di `.baileys_auth`, jadi QR tidak perlu dipindai setiap restart.

Untuk development lokal dengan auto-reload (daemon):
```bash
pnpm run dev
```
*(Menggunakan `nodemon` khusus dev, tidak diinstall di dalam Docker image production).*

## Environment

`.env.example`:

```env
HERMES_ENABLED=true
HERMES_URL=http://host.docker.internal:8642/v1/chat/completions
HERMES_TOKEN=
RATE_LIMIT=100
ALLOW_PRIVATE_BACKEND=true
```

Hermes aktif secara default. Saat aktif, `HERMES_URL` dan `HERMES_TOKEN` wajib diisi. Gateway tidak diam-diam mengirim data ke backend generic.
Untuk mematikan Hermes dan memakai n8n atau backend lain, set `HERMES_ENABLED=false`.

`BACKEND_URL` adalah endpoint HTTP backend, bukan URL WhatsApp. Gateway mengirim `POST` JSON ke endpoint ini.
Private backend host ditolak secara default. Set `ALLOW_PRIVATE_BACKEND=true` untuk Docker, intranet, atau localhost backend.

Health: `GET /healthz` untuk liveness, `GET /readyz` untuk readiness pada port `3001` default (tanpa auth untuk Docker/K8s). Override dengan `PORT`.
Rate Limit: Maksimum pesan per jam per sender via `RATE_LIMIT` (default: 100, set `0` untuk nonaktifkan limit).
Jika WhatsApp disconnected lebih dari 60 detik, proses exit dengan code 1 agar orchestrator restart. Override dengan `DISCONNECT_EXIT_MS`.

## Backend contract

Request:

```json
{
  "chat_type": "dm",
  "chat_id": "628xxx@c.us",
  "sender_id": "628xxx@c.us",
  "message_id": "true_xxx",
  "text": "Hello",
  "is_bot_mentioned": true,
  "mentioned_bot_ids": ["bot-id"],
  "reply": null,
  "response_mentions": []
}
```

Response sukses:

```json
{ "text": "Jawaban bot" }
```

Response kosong membuat gateway tidak mengirim balasan. HTTP error diteruskan ke error handler dan tidak dikirim sebagai pesan WhatsApp.

## n8n

1. Buat workflow baru.
2. Tambah node **Webhook**.
3. Method: `POST`.
4. Copy Production URL ke `.env`:

```env
BACKEND_URL=https://n8n.example.com/webhook/whatsapp-gateway
```

5. Tambah node AI atau business logic.
6. Tambah **Respond to Webhook**.
7. Return JSON:

```json
{ "text": "={{$json.output}}" }
```

Sesuaikan `output` dengan field hasil node AI.

## Hermes

Hermes menggunakan endpoint OpenAI-compatible `/v1/chat/completions` via `api_server` (default port 8642).

Gateway secara otomatis mendeteksi format `/v1/chat/completions` dan menyusun body `{"model": "...", "messages": [...]}` serta menambahkan header session scoping WhatsApp:
- `Authorization: Bearer <API_SERVER_KEY>`
- `X-Hermes-Session-Key: <chat_id>`
- `X-Hermes-Session-Id: <chat_id>`

Contoh konfigurasi di `.env`:

```env
HERMES_ENABLED=true
HERMES_URL=http://<host-hermes>:8642/v1/chat/completions
HERMES_TOKEN=<API_SERVER_KEY>
ALLOW_PRIVATE_BACKEND=true
```

Jika gateway dan Hermes sama-sama Docker Compose service:

```env
HERMES_URL=http://hermes:8642/v1/chat/completions
```

Jika Hermes berjalan di host atau node Tailscale:

```env
HERMES_URL=http://100.69.97.123:8642/v1/chat/completions
```

## Docker

Pull:

```bash
docker pull ferdignatius/ai-wa-gateway:latest
```

Run:

```bash
docker run -it --init \
  --shm-size=256m \
  --env-file .env \
  -v wa-gateway-auth:/app/.wwebjs_auth \
  -v wa-gateway-cache:/app/.wwebjs_cache \
  ferdignatius/ai-wa-gateway:latest
```

Build lokal:

```bash
docker build -t ferdignatius/ai-wa-gateway:latest .
```

Scan QR dari terminal container. Volume auth menjaga session WhatsApp.

## Docker Compose

Requirements: Docker Desktop with Compose v2.

```powershell
Copy-Item .env.example .env
```

Set `HERMES_TOKEN` in `.env`, then start both services:

```bash
docker compose up -d

- DM: semua pesan teks diproses.
- Self-message dari bot diabaikan otomatis.
- Group: hanya pesan dengan `mentionedJid` bot diproses.
- Group tanpa mention atau mention bot lain: diabaikan.
- Duplicate `messageId`: ditolak.
- Quoted context: dibaca maksimal 4.000 karakter.
- Media tanpa caption: diabaikan.
- Caption media: diproses.
- Response group mention semua user yang men-tag bot.
- Typing delay random 1-2 detik.
- Data sensitif disensor sebelum dikirim ke backend.
- Request akses filesystem, DB, credential, environment, atau private data ditolak.

## Security

Jangan commit `.env` atau `.baileys_auth`. Jangan masukkan token backend ke payload. Auth header belum dikonfigurasi, jadi pasang auth di reverse proxy atau tambahkan transport auth sebelum expose endpoint ke internet.

## Test

```bash
pnpm test
```

## Troubleshooting

`Missing BACKEND_URL`

- Copy `.env.example` menjadi `.env`.
- Pastikan environment variable tersedia di shell atau Docker.

`Missing BACKEND_TOKEN`

- Pastikan `BACKEND_TOKEN` tersedia di `.env` atau environment container.

QR muncul setiap restart

- Pastikan volume `baileys-auth` atau folder `.baileys_auth` dipersist.
- Jangan hapus folder atau Docker volume auth.

Backend tidak membalas

- Pastikan endpoint menerima `POST` JSON.
- Pastikan response punya field string `text` (n8n/generic) atau `choices[0].message.content` (Hermes/OpenAI).
- Test URL dari environment gateway, bukan hanya dari host.
