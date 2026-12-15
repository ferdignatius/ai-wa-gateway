# Changelog

## v2.0.0 — 2026-12-15

- Port gateway satu akun dari Node.js dan Baileys ke Go dan Whatsmeow. Source dan tes Go berada di `src/`.
- Pertahankan integrasi Hermes Chat Completions dan webhook n8n, kontrak health/readiness, filter pesan, redaksi, serta penanganan kutipan dan mention grup.
- Image Docker berisi binary Go dan sertifikat TLS. Compose memakai volume `whatsmeow-auth` untuk data sesi perangkat di SQLite.
- URL tujuan harus langsung menerima request. Gateway menolak redirect dan alamat backend privat kecuali diizinkan secara eksplisit. Gangguan transport dengan status eksekusi tidak diketahui tidak dicoba ulang.
- DM kini memerlukan nomor terverifikasi yang terdaftar di `WHATSAPP_ALLOWED_USERS`. Anggota grup tetap memakai aturan mention. Identitas yang hanya tersedia sebagai LID mempertahankan penanda `@lid`.
- Pesan pemulihan eksplisit dari Whatsmeow melewati filter dan dedup yang sama seperti pesan baru. HTTP `429` dan `5xx` tidak diulang otomatis.

### Migrasi dari v1

Hentikan gateway Node sebelum menjalankan v2 untuk akun yang sama. Sebelum startup, isi `WHATSAPP_ALLOWED_USERS` dengan nomor yang boleh memakai DM. Pindai QR sekali untuk membuat sesi Whatsmeow, lalu simpan volume Baileys lama untuk rollback ke commit `e06e548`. Lihat [panduan migrasi dan benchmark](README.md#migrasi-dari-nodejs).

### Verifikasi

Kontrak Hermes dan n8n diuji dengan stub HTTP. Penyimpanan SQLite diuji dengan membuka ulang database. Smoke test Docker membuktikan QR muncul dan health endpoint berfungsi. Uji reconnect dengan akun WhatsApp tertaut dan integrasi live Hermes/n8n masih perlu dijalankan sebelum cutover.
