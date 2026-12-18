# AI WhatsApp Gateway

Gateway satu akun yang meneruskan pesan WhatsApp ke Hermes Agent, n8n, atau backend HTTP lain. Runtime memakai Go dan Whatsmeow. SQLite dipakai untuk data sesi dan perangkat yang dikelola Whatsmeow.

```text
WhatsApp ↔ Whatsmeow / Go → Hermes atau webhook n8n
```

## Mulai

Salin `.env.example` menjadi `.env` dan isi URL serta token backend. Isi `WHATSAPP_ALLOWED_USERS` dengan nomor internasional yang boleh DM bot, dipisah koma. Untuk Go lokal, gunakan Go 1.26.12 atau versi yang lebih baru. Jalankan `go run ./src` dari root repo, lalu pindai QR di terminal melalui **Perangkat tertaut** di WhatsApp.

Jalankan gateway lewat Docker Compose.

```sh
docker compose up --build -d
docker compose logs -f gateway
```

Pindai QR di log container. Compose membangun image dari checkout dan menyimpan sesi di volume `whatsmeow-auth`. Pada host Linux, ganti `host.docker.internal` dengan nama service Docker atau alamat backend yang dapat dicapai dari container. Untuk run tanpa Compose, build image dengan `docker build -t ai-wa-gateway:go .` dan mount volume ke `/app/.whatsmeow_auth`.

Untuk deploy pada server yang sudah memakai Cloudflare Tunnel/Nginx Proxy Manager dan Hermes, ikuti [panduan deployment single-node](docs/deployment.md). Panduan tersebut memakai image Docker Hub versi `2.0.0`, network backend privat, dan tidak mem-publish port gateway ke internet.

## Konfigurasi

| Variabel | Kegunaan |
| --- | --- |
| `HERMES_ENABLED` | `true` menghubungkan gateway ke Hermes yang sudah berjalan. Set `false` untuk memakai `BACKEND_URL` dan `BACKEND_TOKEN` |
| `HERMES_URL`, `HERMES_TOKEN` | Endpoint dan bearer token Hermes. Ketika kosong, masing-masing memakai nilai `BACKEND_URL` atau `BACKEND_TOKEN` |
| `BACKEND_URL`, `BACKEND_TOKEN` | Endpoint POST dan bearer token untuk n8n atau webhook HTTP |
| `HERMES_MODEL`, `HERMES_SYSTEM_PROMPT` | Model default `hermes` dan system prompt opsional untuk format chat completions |
| `ALLOW_PRIVATE_BACKEND` | Default `false`. Set `true` jika backend memang ada di localhost atau jaringan privat |
| `HOST`, `PORT` | Bind health server. Default `0.0.0.0:13001`. Compose lokal mem-publish port yang sama ke host |
| `RATE_LIMIT` | Maksimum pesan per jam per pengirim. Default `100`. Nilai `0` menonaktifkan batas ini |
| `WHATSAPP_ALLOWED_USERS` | Nomor internasional yang boleh DM bot, dipisahkan dengan koma dan boleh diawali `+`. Default kosong menolak semua DM. Mode grup tetap memakai aturan mention |
| `DISCONNECT_EXIT_MS` | Batas waktu koneksi putus sebelum proses exit agar orchestrator dapat restart. Default `60000` |
| `WHATSMEOW_AUTH_DIR` | Lokasi sesi lokal. Default `.whatsmeow_auth`. Compose memakai lokasi default di `/app` |

Proses membaca `.env` jika tersedia. Variabel dari shell atau container tetap diutamakan. `GET /healthz` menunjukkan proses hidup. `GET /readyz` mengembalikan `503` saat WhatsApp belum terhubung atau gateway sedang berhenti. Keduanya menampilkan `pending`, jumlah pesan yang dibuang karena antrean penuh sejak proses mulai (`queue_dropped`), dan `backend_status` berdasarkan request terakhir atau status circuit breaker.

## Inisialisasi backend

Pilih satu backend untuk gateway. Setelah mengubah `.env`, restart gateway agar konfigurasi baru dipakai. Di bawah ini contoh untuk Hermes Agent dan n8n yang sudah berjalan.

### Hubungkan ke Hermes Agent

Pastikan API server Hermes aktif (`API_SERVER_ENABLED=true`) dan gateway bisa menjangkau alamatnya. Set konfigurasi berikut di `.env` gateway:

```dotenv
HERMES_ENABLED=true
HERMES_URL=http://host.docker.internal:8642/v1/chat/completions
HERMES_TOKEN=isi-dengan-API_SERVER_KEY-dari-Hermes
HERMES_MODEL=hermes
```

Jika Hermes berjalan pada container lain di Docker network yang sama, ganti `host.docker.internal` dengan nama service/container Hermes, misalnya `http://hermes:8642/v1/chat/completions`. Jika Hermes berjalan langsung di host, `host.docker.internal` biasanya sesuai untuk Docker Desktop. Pada Docker Engine Linux, tambahkan pemetaan `host.docker.internal:host-gateway` ke service `gateway` pada `docker-compose.yml` jika nama tersebut belum bisa di-resolve.

Hermes secara default hanya bind ke `127.0.0.1`. Agar container gateway dapat mengakses API server Hermes di host atau container lain, atur `API_SERVER_HOST=0.0.0.0` pada Hermes dan batasi akses port 8642 ke jaringan tepercaya. Tetap gunakan `API_SERVER_KEY` yang kuat; API server Hermes memberi akses ke tool agent.

### Hubungkan ke n8n

Buat workflow n8n yang dimulai dengan node **Webhook** metode `POST`, lalu tambahkan pemrosesan pesan dan node **Respond to Webhook**. Aktifkan/publish workflow dan gunakan **Production URL** dari node Webhook. Respons node harus berupa JSON dengan field `text`, contohnya `{"text":"Halo dari n8n"}`. Respons kosong atau tanpa `text` tidak mengirim balasan WhatsApp.

Set konfigurasi berikut di `.env` gateway:

```dotenv
HERMES_ENABLED=false
BACKEND_URL=https://n8n.example.com/webhook/whatsapp
BACKEND_TOKEN=token-yang-sama-dengan-autentikasi-webhook
```

Gateway mensyaratkan `BACKEND_TOKEN` non-kosong. Atur autentikasi Header Auth pada Webhook n8n untuk header `Authorization` dengan nilai `Bearer <BACKEND_TOKEN>`. Jika n8n berjalan pada container di Docker network yang sama, gunakan URL internal service, misalnya `http://n8n:5678/webhook/whatsapp`. Untuk n8n di host, gunakan `http://host.docker.internal:5678/webhook/whatsapp`. Saat backend berada di jaringan privat, set `ALLOW_PRIVATE_BACKEND=true` hanya jika memang diperlukan.

Simpan konfigurasi lalu jalankan atau restart gateway:

```sh
docker compose up --build -d
docker compose logs -f gateway
```

Periksa `http://localhost:13001/healthz` untuk status proses dan `/readyz` untuk status koneksi WhatsApp. Gateway memberi POST ke backend saat menerima pesan yang lolos aturan akses; uji dengan nomor allowlist atau mention grup setelah WhatsApp tertaut.

Gateway mempertahankan kontrak payload untuk kedua backend. Hermes menerima format OpenAI di `/v1/chat/completions`, menyertakan kutipan pada pesan user, dan memakai ID chat untuk header `X-Hermes-Session-Key` serta `X-Hermes-Session-Id`. Balasan dibaca dari `choices[0].message.content`. n8n menerima objek JSON di bawah dan membalas melalui field `text`.

```json
{
  "chat_type": "dm",
  "chat_id": "628123456789@s.whatsapp.net",
  "sender_id": "628123456789@c.us",
  "message_id": "message-id",
  "text": "Halo",
  "is_bot_mentioned": true,
  "mentioned_bot_ids": [],
  "reply": null,
  "response_mentions": []
}
```

Field `reply` berisi `message_id`, `sender_id`, dan `text` jika ada kutipan. ID chat mempertahankan alamat transport. Field sender dan mention memakai format kompatibilitas `@c.us` untuk nomor terverifikasi dan mempertahankan `@lid` jika nomor belum diketahui. DM hanya diproses jika nomor pengirim terverifikasi dan masuk allowlist. Di grup, anggota tetap bisa memicu bot lewat mention. Keluaran grup membawa maksimal tiga mention. Pesan sendiri, tag-all, media tanpa caption, dan duplikat diabaikan.

## Migrasi dari Node.js

1. Cadangkan konfigurasi dan volume Baileys. Hentikan proses lama sebelum menjalankan Go untuk akun yang sama.
2. Pertahankan konfigurasi backend yang ada. Jalankan image Go atau `go run ./src` dari root repo, lalu pindai QR baru sekali. Sesi Baileys tidak dapat diimpor.
3. Pastikan `/readyz` memberi `200`, lalu uji DM dan mention grup ke backend uji. Restart gateway dengan volume yang sama dan pastikan sesi kembali tanpa scan.
4. Untuk rollback, hentikan Go dan mulai versi Node.js dari commit `e06e548` menggunakan volume Baileys lama. Pairing ulang versi Node mungkin diperlukan jika WhatsApp sudah mencabut perangkat lama.

### Perubahan perilaku

- Runtime Node.js dan opsi `BAILEYS_LOG_LEVEL` digantikan oleh Go dan log keputusan terstruktur. Log tidak menyertakan teks pesan, bearer token, atau body error backend.
- Backend HTTP harus menerima request langsung. Redirect ditolak agar bearer token tidak diteruskan. Saat akses privat dimatikan, hostname yang meresolusi ke alamat privat juga ditolak. Nama service Docker internal memerlukan `ALLOW_PRIVATE_BACKEND=true`.
- Gateway hanya mencoba ulang jika koneksi backend belum terbentuk. HTTP `429`, `5xx`, dan gangguan dengan status pengiriman yang belum diketahui tidak memicu retry otomatis. Fallback WhatsApp tanpa metadata mention hanya dilakukan bila server mengembalikan penolakan eksplisit.
- Sinkronisasi riwayat biasa, edit, dan broadcast diabaikan. Pesan yang ditandai Whatsmeow sebagai hasil pemulihan tetap melalui aturan akses, mention, dan dedup biasa.
- Gateway memfilter pesan sebelum memasukkannya ke antrean. Antrean dan dedup berada di memori. Saat menerima sinyal stop dan WhatsApp terhubung, gateway berhenti menerima pesan baru dan memberi worker hingga dua menit untuk menuntaskan antrean. Crash, penghentian paksa, atau antrean yang belum selesai saat batas waktu tercapai bisa menyebabkan pesan hilang.
- Circuit breaker menghitung kegagalan transport, respons backend yang tidak bisa diproses, dan HTTP 5xx. Penolakan HTTP 4xx, termasuk 429, dilaporkan sebagai `request_rejected` dan tidak menambah hitungan kegagalan.

Simpan `.env` dan direktori sesi di lokasi privat. Redaksi dan filter permintaan akses privat adalah lapisan tambahan. Izin tool serta data yang bisa dibaca agent tetap dikontrol di Hermes atau n8n.

## Verifikasi

```sh
go test ./...
go vet ./...
docker compose config --quiet
docker compose build
```

Tes Go memakai backend HTTP stub dan SQLite sementara. Uji akun WhatsApp tertaut dan smoke test Hermes atau n8n aktual tetap membutuhkan instance uji beserta kredensialnya.

### Benchmark sintetis

Baseline Node dari `e06e548` dan port Go diuji di host Windows yang sama. Tiap versi menjalankan tiga putaran berisi 15.000 pesan sintetis dengan campuran DM dan mention grup, redaksi dan kutipan, dedup, serta POST ke stub HTTP lokal yang sama. Angka berikut adalah median per putaran.

| Metrik | Node | Go |
| --- | ---: | ---: |
| Waktu CPU proses | 17,84 detik | 3,05 detik |
| Peak working set proses | 271,1 MiB | 24,1 MiB |
| Waktu total | 19,69 detik | 4,29 detik |

Dalam uji Go terpisah dengan 180.000 pesan, heap setelah GC berada di 3,58–3,76 MiB dan jumlah goroutine tetap 4 pada enam titik pengukuran. Benchmark hanya mencakup jalur pemrosesan pesan dan HTTP. Angka tersebut belum membuktikan penggunaan resource atau stabilitas jangka panjang dengan socket WhatsApp tertaut.

Image yang dilaporkan Docker turun dari **140,8 MB** menjadi **7,3 MB**. Dalam smoke test dengan sesi kosong, kedua container menampilkan QR, merespons `/healthz` dengan `200`, dan merespons `/readyz` dengan `503`. Median penggunaan memori dalam tiga sampel Docker adalah **55,5 MiB** untuk Node dan **8,4 MiB** untuk Go. Ini mengukur kondisi menunggu pairing.
