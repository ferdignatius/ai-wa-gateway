# Deploy di server Docker single-node

Panduan ini menempatkan gateway WhatsApp di server yang sudah menjalankan Cloudflare Tunnel, Nginx Proxy Manager (NPM), Hermes, dan service lain.

## Penempatan pada arsitektur server

Gateway ini membuat koneksi keluar ke WhatsApp dan mengirim request ke API Hermes. Gateway tidak menyediakan API publik untuk menerima pesan dari internet. Karena itu:

- Jangan tambahkan `wagateway-app` ke Cloudflare Tunnel atau buat Proxy Host NPM ke gateway.
- Jangan publish port `13001` ke host. Docker healthcheck memeriksa `/healthz` dari dalam container.
- Jangan tempatkan gateway hanya di `data-tier` yang tidak punya egress. Gateway harus bisa membuka koneksi keluar ke WhatsApp.
- Izinkan DNS dan koneksi keluar TCP port `443` dari host/container gateway ke layanan WhatsApp. Jangan mengandalkan allowlist IP statis untuk endpoint WhatsApp.
- Jangan hubungkan gateway ke `proxy-tier` jika tujuannya hanya mencapai Hermes. Gunakan network bridge privat `wa-backend-tier`, dan hubungkan hanya gateway serta Hermes (atau n8n jika dipilih sebagai backend).
- `wa-gateway` memakai volume SQLite sendiri untuk session Whatsmeow. Gateway tidak perlu koneksi langsung ke Postgres, Redis, RabbitMQ, atau worker fleet.
- Jalankan tepat satu replika untuk satu akun dan satu volume session. Jangan hidupkan V1 dan V2 bersamaan untuk akun yang sama.

Gateway menggunakan [Whatsmeow](https://github.com/tulir/whatsmeow), library untuk protokol WhatsApp Web multi-device, bukan WhatsApp Business Platform resmi. WhatsApp menyatakan penautan ke aplikasi tidak resmi dapat menyebabkan pembatasan atau ban akun ([linked devices](https://faq.whatsapp.com/378279804439436/), [temporary bans](https://faq.whatsapp.com/1848531392146538/)). Pakai nomor khusus yang siap menanggung risiko ini.

## 1. Siapkan network khusus

Jalankan sekali di host Docker. Ini membuat bridge network biasa dengan konektivitas keluar; jangan buat sebagai `internal` network.

```sh
docker network create wa-backend-tier
```

Tambahkan network eksternal ini ke Compose Hermes. Contoh bagian yang perlu digabungkan ke file Hermes yang sudah ada:

```yaml
services:
  hermes:
    environment:
      API_SERVER_ENABLED: "true"
      API_SERVER_HOST: 0.0.0.0
      API_SERVER_PORT: "8642"
      API_SERVER_KEY: ${API_SERVER_KEY}
    networks:
      wa-backend-tier:
        aliases:
          - hermes

networks:
  wa-backend-tier:
    external: true
    name: wa-backend-tier
```

Gabungkan network tersebut dengan network Hermes yang sudah ada; jangan mengganti kebutuhan `data-tier` atau network Hermes lainnya. Jangan publish port `8642` ke host dan jangan buat rute NPM ke API ini. Hermes mengikat API ke `0.0.0.0` di container agar gateway dapat mencapainya; artinya container lain pada network Hermes juga dapat mencoba mengakses port tersebut. Jika Hermes tidak memerlukan akses NPM, lepaskan Hermes dari `proxy-tier`. Jika tetap di `proxy-tier`, perlakukan seluruh peer pada network itu sebagai tepercaya dan jangan proxy-kan port API. API Hermes menyediakan tool seperti terminal dan operasi file.

Jika memilih n8n sebagai backend, hubungkan service n8n ke `wa-backend-tier` juga dan gunakan nama service/alias `n8n` pada URL gateway.

## 2. Siapkan konfigurasi gateway

Dari direktori repository di server:

```sh
cp .env.example .env
```

Compose meneruskan pengaturan gateway dari `.env` melalui `env_file`. Isi token sebenarnya, URL internal backend, dan allowlist DM. Untuk Hermes di jaringan Docker server, gunakan contoh berikut.

```dotenv
HERMES_ENABLED=true
HERMES_URL=http://hermes:8642/v1/chat/completions
HERMES_TOKEN=isi-dengan-API_SERVER_KEY-Hermes
HERMES_MODEL=hermes
WHATSAPP_ALLOWED_USERS=628123456789,628987654321
ALLOW_PRIVATE_BACKEND=true
PORT=13001
```

Jangan commit atau bagikan `.env`. `ALLOW_PRIVATE_BACKEND=true` diperlukan karena API Hermes ada di private Docker network; batasi network tersebut ke service yang dipercaya. Allowlist melindungi DM saja. Dengan kebijakan gateway saat ini, anggota grup tetap dapat memanggil bot dengan mention.

## 3. Pull dan jalankan image

File [docker-compose.server.yml](../docker-compose.server.yml) memakai image Go `ferdignatius/ai-wa-gateway:latest`, volume persisten, dan healthcheck internal.

Gateway tidak mem-publish port healthcheck ke host. `PORT=13001` hanya dipakai di dalam container untuk healthcheck.

```sh
docker compose --env-file .env -f docker-compose.server.yml pull
docker compose --env-file .env -f docker-compose.server.yml up -d
```

Lihat QR pairing dari log:

```sh
docker compose -f docker-compose.server.yml logs -f gateway
```

Pindai QR melalui **WhatsApp → Perangkat tertaut → Tautkan perangkat**. Pairing hanya perlu dilakukan pertama kali. Volume `wa-gateway-whatsmeow-auth` mempertahankan session saat container direstart atau image diperbarui.

## 4. Verifikasi dan operasi

```sh
docker compose -f docker-compose.server.yml ps gateway
docker compose -f docker-compose.server.yml logs --since 10m gateway
docker volume inspect wa-gateway-whatsmeow-auth
```

Status container `healthy` menunjukkan health server hidup, sedangkan log `gateway_ready` menunjukkan WhatsApp tersambung. Uji dengan DM dari nomor allowlist dan backend Hermes yang aktif. Healthcheck tidak menguji akses ke Hermes atau pengiriman pesan end-to-end.

Lakukan backup volume sebelum upgrade. Untuk backup SQLite yang konsisten, hentikan container terlebih dahulu:

```sh
docker compose --env-file .env -f docker-compose.server.yml down
mkdir -p backups
docker run --rm -v wa-gateway-whatsmeow-auth:/data -v "$PWD/backups:/backup" alpine \
  tar -czf /backup/wa-gateway-auth-$(date +%Y%m%d-%H%M%S).tar.gz -C /data .
docker compose --env-file .env -f docker-compose.server.yml up -d
```

Backup session sebelum menarik pembaruan `latest` dan deploy image secara manual. Untuk rollback ke versi Go sebelumnya, ubah tag image ke versi tersebut dan jangan jalankan dua replika bersamaan. Session Baileys versi Node tidak dapat dipakai sebagai rollback session Whatsmeow; perpindahan kembali ke Node memerlukan session lamanya dan mungkin pairing ulang.

## Kirim pengingat WhatsApp dari cron Hermes

Isi `WHATSAPP_SEND_TOKEN` dengan token acak tersendiri di `.env` gateway. Simpan token yang sama sebagai secret yang bisa dibaca job Hermes. Dengan Compose server, Hermes dan gateway harus berbagi network `wa-backend-tier`. Port kirim default `13002` hanya perlu dijangkau melalui network Docker. Biarkan port tersebut tanpa pemetaan ke host dan tanpa proxy publik.

Jalankan pola ini dari job Hermes. Ganti nomor dengan salah satu nomor di `WHATSAPP_ALLOWED_USERS`. Gunakan ID unik untuk setiap jadwal pengiriman dan pakai kembali ID yang sama untuk semua retry pengiriman tersebut.

```sh
curl --fail-with-body --silent --show-error --max-time 15 \
  -X POST http://ai-wa-gateway:13002/send \
  -H "Authorization: Bearer ${WHATSAPP_SEND_TOKEN}" \
  -H "Idempotency-Key: ${REMINDER_DELIVERY_ID}" \
  -H 'Content-Type: application/json' \
  --data '{"to":"628123456789","text":"Pengingat rapat jam 09.00"}'
```

Gateway membalas `200` dengan `message_id` setelah WhatsApp mengakui pengiriman. Teks maksimal 4096 karakter.

| Respons | Tindakan job |
| --- | --- |
| `503 whatsapp_not_ready` | Coba lagi dengan ID dan isi yang sama setelah WhatsApp tersambung. |
| `503 send_busy` | Tunggu, lalu coba lagi dengan ID dan isi yang sama. Jalur kirim sedang dipakai dan pengingat belum dikirim. |
| `409 send_in_progress` | Tunggu, lalu coba lagi dengan ID dan isi yang sama. |
| `409 idempotency_key_conflict` | Perbaiki ID yang dipakai untuk dua pesan berbeda. |
| `502 delivery_unknown` | Cek hasilnya sebelum mengirim ulang. Gateway menyimpan status ini untuk ID yang sama. |
| `503 idempotency_capacity_reached` | Tunda job. Gateway sudah menyimpan 4096 ID dan akan menerima ID baru setelah catatan lama kedaluwarsa. |

Hasil per ID disimpan di memori selama 24 jam dan hilang saat proses restart. Setelah restart atau catatan kedaluwarsa, cek hasil pengiriman yang belum pasti sebelum memakai ulang ID.

## Jika backend-nya n8n

Webhook n8n harus berada di `wa-backend-tier`. Ubah `.env` gateway:

```dotenv
HERMES_ENABLED=false
BACKEND_URL=http://n8n:5678/webhook/whatsapp
BACKEND_TOKEN=token-yang-dikonfigurasi-di-n8n
ALLOW_PRIVATE_BACKEND=true
```

Aktifkan/publish workflow Webhook dan kembalikan JSON seperti `{"text":"Jawaban bot"}` lewat node Respond to Webhook. Gateway mensyaratkan token non-kosong, jadi aktifkan autentikasi Header Auth di Webhook dengan header `Authorization` dan nilai `Bearer <BACKEND_TOKEN>`. Jangan memakai Webhook tanpa autentikasi pada private network yang berisi service lain.

Sesudah mengubah backend:

```sh
docker compose --env-file .env -f docker-compose.server.yml up -d
```

## Rollback dan batasan

Rollback aplikasi dengan mengganti tag image ke rilis Go sebelumnya, lalu recreate service. Jangan hapus volume session saat rollback. Pairing dan format penyimpanan Whatsmeow berbeda dari Baileys; proses ini tidak mengembalikan session lama Node.

Gateway memakai antrean dan dedup di memori. Versi gateway yang mendukung drain memberi worker hingga dua menit untuk menuntaskan antrean saat menerima sinyal stop dan WhatsApp terhubung. Docker Compose menyediakan 130 detik sebelum penghentian paksa. Crash atau drain yang melewati batas waktu bisa membuang pesan. Satu host dan satu volume juga berarti gateway ini bukan konfigurasi high availability.
