# Inti Rizome dan nilai jualnya

> **Rizome adalah version control untuk schema Postgres, per objek, bukan per file migrasi.**
> Satu codebase bisa menghasilkan schema yang berbeda untuk tiap edisi atau pelanggan, dan setiap perubahan ke database diperiksa dulu sebelum dijalankan.

## Masalah yang diselesaikan

Kebanyakan alat migrasi memakai satu urutan file: `001`, `002`, `003`, atau timestamp. Urutan itu menimbulkan tiga masalah:

1. **Branch paralel bertabrakan.** Dua orang sama-sama membuat migrasi berikutnya. Perubahannya tidak berhubungan, tetapi nomornya bentrok.
2. **Fitur tidak bisa dipilih.** Migrasi 5 tidak bisa dipasang tanpa 1 sampai 4, walaupun pelanggan tidak membeli fitur di dalamnya.
3. **Database bisa berubah diam-diam.** Ada yang mengubah produksi dengan tangan, dan baru ketahuan saat migrasi berikutnya gagal.

Rizome menghapus urutan itu. Urutan eksekusi dihitung dari hubungan antar objek.

## Cara kerjanya

```text
schema/*.sql  →  objek + hash  →  graf hubungan  →  profile  →  versi  →  plan  →  apply
```

- Schema ditulis sebagai **keadaan akhir**: SQL `CREATE` biasa, tanpa `ALTER` atau `DROP`.
- Setiap tabel, kolom, index, foreign key, view, function, dan trigger menjadi satu **node** dengan hash sendiri.
- Rizome menghitung siapa memakai siapa, lalu membuat SQL perubahannya.

## Nilai jual utama

### 1. Satu schema, banyak edisi (profile)

Profile adalah pilihan objek dari satu schema yang sama.

```hcl
profile "clinic-basic" {
  revision = 3
  features = ["core", "billing", "multi-tenant"]
}

profile "clinic-pro" {
  revision = 5
  extends  = "clinic-basic"
  features = ["onboarding", "profile", "audit", "ai"]
  nodes    = ["view:public.account_view"]
}
```

Di proyek contoh, `clinic-basic` mengirim 14 objek dan meninggalkan 22. Rizome menyebut alasan untuk setiap objek yang tidak ikut:

```text
profile clinic-basic (revision 3): 14 shipped, 22 left out
  + table:public.invoice
  - column:public.account.email  (feature onboarding is not selected)
  - extension:public.vector      (feature ai is not selected)
```

Aturannya:

- Objek hanya ikut kalau dipilih. Tidak ada yang ditambahkan diam-diam.
- Objek hanya ikut kalau semua yang dipakainya juga ikut.
- Kalau sebuah trigger tertinggal, Rizome memberi peringatan karena perilaku aplikasi bisa berubah.

**Nilainya:** paket Basic, Pro, dan Enterprise, atau pelanggan on-prem dengan fitur berbeda, cukup dari satu codebase. Tidak perlu fork schema.

### 2. Versi migrasi per profile

Setiap profile punya nomor versi sendiri: `clinic-basic` bisa di 2.4.0 saat `clinic-pro` masih di 1.2.0.

- Satu versi mengunci hash dari setiap objek di dalamnya, dan tidak pernah diubah lagi.
- Versi dibangun dulu di database sementara sebelum file versinya ditulis.
- Kalau dibangun ulang dan hasilnya beda dari hash yang dikunci, Rizome menolak.

Versi ini adalah versi **migrasi**, bukan versi program Rizome.

**Nilainya:** pertanyaan "pelanggan A sekarang pakai schema yang mana?" selalu punya jawaban pasti.

### 3. Branch paralel tidak bertabrakan

Setiap perubahan mencatat hash awal dan hash akhir dari objek yang disentuh.

- Beda objek: tidak pernah konflik, urutan merge bebas.
- Objek sama: konflik hanya di objek itu, dan ketahuan sebelum merge.
- Tidak ada file kunci bersama yang diperebutkan semua branch.

**Nilainya:** cocok untuk tim besar, dan untuk beberapa AI agent yang bekerja bersamaan di satu repo.

### 4. Lihat dulu, baru jalankan

`rizome plan` hanya membaca database asli, dan mencoba perubahannya di database sementara. Hasilnya SQL lengkap yang bisa dibaca orang.

```sql
-- step 1 of 2 · one transaction
BEGIN;
ALTER TABLE "public"."account" ADD COLUMN "email" text COLLATE "pg_catalog"."default";
CREATE VIEW "public"."account_view" AS ...;
COMMIT;
-- step 2 of 2 · outside transaction (@rizome:online)
CREATE INDEX CONCURRENTLY account_org_email ON public.account USING btree (org, email);
```

Perubahan berisiko diberi nama dan harus disetujui per jenis, misalnya `DELETES_DATA`, `ACQUIRES_SHARE_LOCK`, atau `INDEX_GAP`. Kalau database berubah setelah plan direview, apply ditolak dan plan harus dibuat ulang.

**Nilainya:** tidak ada kejutan di produksi, dan reviewer melihat SQL yang benar-benar akan jalan.

### 5. Perubahan manual di database ketahuan (drift)

Rizome menyimpan hash dari setiap objek yang pernah diterapkan. Sebelum apply, hash itu dibandingkan dengan isi database yang sebenarnya.

- Ada yang berbeda: apply berhenti dan objeknya disebut.
- Hotfix yang memang benar bisa ditarik kembali ke file schema dengan `rizome pull`.

**Nilainya:** isi repo dan isi database bisa dibuktikan sama, bukan diasumsikan.

### 6. Hubungan antar objek dihitung otomatis

Mengubah kolom langsung memperlihatkan view, index, function, dan trigger yang ikut terdampak, lengkap dengan file dan barisnya.

- Hubungan dihitung sampai tingkat kolom.
- Function PL/pgSQL diperiksa dengan `plpgsql_check`, jadi function yang memakai kolom yang sudah hilang ketahuan sebelum rilis.
- Untuk SQL dinamis yang tidak bisa dibaca otomatis, hubungannya ditulis dengan `@rizome:uses`.

### 7. Bisa dipasang di server pelanggan tanpa internet

`rizome bundle` membungkus satu versi menjadi paket yang ditandatangani (ed25519). Di tempat pelanggan, paket itu direncanakan dan diterapkan tanpa akses ke repo.

- Syarat server, misalnya extension tertentu, diperiksa sebelum ada yang diubah.
- Paket dengan tanda tangan yang salah ditolak.

**Nilainya:** pelanggan on-prem mendapat proses yang sama amannya dengan cloud.

### 8. Riwayat bisa dibaca

- Setiap perubahan punya file sendiri berisi alasan, objek yang berubah, SQL, dan diagram.
- `rizome log` memperlihatkan riwayat satu objek.
- `rizome blame` memperlihatkan perubahan mana yang membuat tiap bagian tabel.

### 9. Ramah untuk CI dan AI agent

- Semua perintah bisa mengeluarkan `--json`.
- Error punya kode tetap, dan bisa menyertakan lokasi serta langkah perbaikannya.
- `rizome init` membuat konfigurasi, CI, hook sebelum push, dan panduan untuk AI agent.

## Dibandingkan dengan migrasi bernomor

| | Migrasi bernomor | Rizome |
| --- | --- | --- |
| Yang ditulis | Langkah perubahan | Keadaan akhir schema |
| Urutan | Nomor atau timestamp | Hubungan antar objek |
| Dua branch, objek berbeda | Bisa bentrok | Tidak bentrok |
| Edisi dengan fitur berbeda | Fork atau logika sendiri | Profile |
| Satuan yang dirilis | Semua file sampai nomor N | Versi per profile |
| Perubahan manual di database | Sering tidak ketahuan | Apply berhenti |

Tabel ini membandingkan dengan pola migrasi bernomor secara umum. Fitur tiap alat bisa berbeda.

## Hubungannya dengan Rizome Cloud

Rizome Cloud memakai mesin yang sama lewat dashboard. Tambahan yang sedang dibangun: schema ditulis di `schema.rizome`, lalu API GraphQL mengikuti schema yang diterapkan, dan aplikasi React membacanya dengan `useRizome`.

```ts
const db = useRizome('main', { profile: 'basic', version: '1.2.0' })
```

Profile dan versi migrasi dari mesin inti ikut sampai ke frontend. Satu batasan: setelan ini memilih bentuk API yang dilihat aplikasi. Isi database tidak ikut dimigrasi atau dikembalikan.

## Yang belum ada

Jangan dijanjikan dulu ke calon pengguna:

- Database selain PostgreSQL. Tes integrasinya berjalan di Postgres 14 dan 18.
- Migrasi isi data, seeder, dan backfill. Rizome hanya mengurus schema.
- Down migration otomatis. Kembali ke versi lama dilakukan lewat plan biasa, dan data yang sudah terhapus tidak kembali.
- **Ganti nama tabel atau kolom tanpa kehilangan data (`renamed-from`, P0).** Sebelum fitur ini ada, rename terbaca sebagai hapus lalu buat baru. Plan memberi tanda `DELETES_DATA`, dan data lama hilang kalau disetujui.
- Pemeriksaan data sebelum perubahan (`assert`, P1).
- Penulisan ulang tabel besar secara bertahap tanpa mengunci (expand/contract).

## Kalimat siap pakai

- **Satu kalimat:** Rizome adalah Git untuk schema Postgres, dengan versi terpisah untuk setiap edisi produk.
- **Untuk CTO:** Satu codebase untuk semua edisi, dan setiap perubahan produksi bisa direview sebelum jalan.
- **Untuk developer:** Tulis bentuk akhir tabelnya. Urutan, `ALTER`, dan index diurus Rizome.
- **Untuk produk on-prem:** Setiap pelanggan mendapat schema sesuai paketnya, dalam paket bertanda tangan yang bisa dipasang offline.
