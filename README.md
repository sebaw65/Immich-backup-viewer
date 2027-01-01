# Backup Viewer for Immich

Shows an [Immich](https://immich.app) backup (photo folders + database dump) in Immich's original interface. A single `.exe` file, no server, Docker or Postgres needed. It can also find photos that several accounts store twice, in the backup or on a running Immich server.

## Usage

1. Put `BackupViewer.exe` next to the backup, for example:

   ```
   E:\backup\
     BackupViewer.exe
     library\  upload\  thumbs\  encoded-video\  profile\
     backups\immich-db-backup-….sql.gz
   ```

2. Run it. The program finds the newest dump and the photo folder by itself. If it cannot, it asks for the paths. To choose another backup later, use the account menu: “Zmień użytkownika” (Change user) → “Otwórz inny backup” (Open another backup).

The program's own texts are in Polish for now.

Windows may warn about an unknown publisher, because the file is not signed: “More info” → “Run anyway”.

## Good to know

- Photos and the dump are only ever opened for reading. The program writes only to the `BackupViewer-data` folder next to the exe (index, missing thumbnails, window profile, `log.txt`). You can delete that folder; it will be created again.
- The dump alone is not enough, the files are needed too. Without `thumbs`, photo thumbnails are made from the originals (JPEG, PNG, WebP, HEIC, TIFF), while videos and RAW files have no thumbnails.
- There is no login: whoever has the drive can see the photos. The locked folder asks for the PIN from Immich, but the files on the drive are not encrypted.
- Photos from external libraries are visible only if their folders are in the backup too.
- Searching by what is in a photo does not work. The map downloads its tiles from the internet (`tiles.immich.cloud`).
- The dump has to be plain SQL (`.sql` or `.sql.gz`), which is what Immich makes.
- The window is Edge or Chrome in app mode. The program ends 10 to 20 seconds after the window is closed.

The paths can also be set in `BackupViewer-data\config.json` (relative to the exe): `{"dump": "backups\\file.sql.gz", "media": "."}`

## Duplicates between accounts

Immich looks for duplicates within one account only. The “Duplikaty” (Duplicates) button in the sidebar finds identical files that more than one account has:

1. Enter the address of your Immich server and add an API key for each account (permissions `user.read`, `asset.read`, `asset.view`, `album.read`), then search. Or search the open backup, which needs no server.
2. Look through the pairs and mark each one “Połącz” (Join) or “Pomiń” (Skip).
3. Download the script, copy it to the server and run it there as root, or inside the Immich container if you use Docker:

   ```
   sh polacz-duplikaty.sh            # compares the files and reports, changes nothing
   sh polacz-duplikaty.sh --polacz   # joins them
   sh polacz-duplikaty.sh --cofnij   # splits them into separate copies again
   ```

The script turns the identical files into hard links: each account keeps its photo, albums and favorites, but the data is on the disk once. Deleting the photo in one account leaves it in the other. Immich's database is not touched.

- Make a fresh backup first. Immich does not officially support this; it works because Immich never rewrites an original file in place.
- Both files have to be on the same file system and have the same owner and permissions. The script compares them byte by byte and skips those that differ.
- Joined files share one modification date. Immich uses it only for photos without a date of their own.
- Thumbnails, photos in the locked folder, the trash, external libraries and the video part of live photos are left alone.
- A backup that copies file by file stores the joined files separately, so it does not get smaller.
- The program only reads from the server. It keeps API keys in memory until it is closed; the address and your decisions are saved in `BackupViewer-data\duplicates.json`.

## Building

Needed: Go 1.26+, Node 24+, pnpm, git and bash (Git Bash on Windows).

```bash
./web/build.sh   # downloads Immich v4.0.1, makes its web app read-only, writes it to web/dist
go test .
GOOS=windows GOARCH=amd64 go build -tags nodynamic -trimpath -ldflags "-s -w -H windowsgui" -o BackupViewer.exe .
```

For working on the code: `go run . -dir /path/to/backup -no-window` prints the address instead of opening a window.

| File | What it does |
| --- | --- |
| `dump.go` | reads the tables from a `pg_dump` dump |
| `library.go` | builds the library and the index from them, knows the table names of older Immich versions |
| `paths.go` | looks for the backup and turns server paths into files on the drive |
| `api.go`, `media.go` | answer the web app the way the Immich server does, read only |
| `duplicates.go`, `duplicates.html` | the duplicates page: reads from the server or the backup, saves decisions |
| `link-duplicates.sh` | template of the script that joins the files on the server |
| `main.go`, `window_*.go`, `start.html` | the program, its window and the start page |
| `web/patch.mjs` | changes to the Immich web app |

## License

[AGPL-3.0](LICENSE). Anyone may use the program for free, privately and commercially, and may also change and distribute it. Whoever passes the program on, changed or not, has to keep the same license and make the source code available.

The interface is a modified version of the [Immich 4.0.1](https://github.com/immich-app/immich/tree/v4.0.1) interface (AGPL-3.0). The HEIC decoder contains [imazen/heic](https://github.com/imazen/heic) (AGPL-3.0). The program shows the licenses of the other libraries under the link “Licencje i kod źródłowy” (Licenses and source code). The FUTO Backups component is removed during the build, because it has a different license.

The project is not affiliated with the Immich team or FUTO. The name Immich only says what the program works with. The program's own icon is in `web/brand`; after changing it, refresh the exe resources: `go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64`.
