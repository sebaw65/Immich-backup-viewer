# Backup Viewer for Immich

Shows an [Immich](https://immich.app) backup (photo folders + database dump) in Immich's original interface. A single file for Windows, macOS or Linux; no server, Docker or Postgres needed. It can also find photos that several accounts store twice, in the backup or on a running Immich server, move photos from one account of a server to another, and copy the backup to several disks at once.

## Usage

1. Put the program (`BackupViewer.exe` on Windows, `BackupViewer` on macOS and Linux) next to the backup, for example:

   ```
   E:\backup\
     BackupViewer.exe
     library\  upload\  thumbs\  encoded-video\  profile\
     backups\immich-db-backup-….sql.gz
   ```

2. Run it. The program finds the newest dump and the photo folder by itself. If it cannot, it asks for the paths. To choose another backup later, use the account menu: “Zmień użytkownika” (Change user) → “Otwórz inny backup” (Open another backup).

The program's own texts are in Polish for now.

The [changelog](CHANGELOG.md) lists what is new in each release.

Windows may warn about an unknown publisher, because the file is not signed: “More info” → “Run anyway”.

On macOS and Linux, unpack the archive first: `BackupViewer-macos.tar.gz` (Intel and Apple processors, macOS 12 or newer), `BackupViewer-linux-x64.tar.gz` or `BackupViewer-linux-arm64.tar.gz`. macOS blocks the first start, because the file is not signed by Apple: open System Settings → Privacy & Security and click “Open Anyway”. On a Mac the program runs in a Terminal window, which has to stay open.

## Good to know

- Photos and the dump are only ever opened for reading. The program writes only to the `BackupViewer-data` folder next to the program (index, missing thumbnails, window profile, settings, `log.txt`). You can delete that folder; it will be created again. Only the copy page writes elsewhere: to the places you choose there.
- The dump alone is not enough, the files are needed too. Without `thumbs`, photo thumbnails are made from the originals (JPEG, PNG, WebP, HEIC, TIFF), while videos and RAW files have no thumbnails.
- There is no login: whoever has the drive can see the photos. The locked folder asks for the PIN from Immich, but the files on the drive are not encrypted.
- Photos from external libraries are visible only if their folders are in the backup too.
- Searching by what is in a photo does not work. The map downloads its tiles from the internet (`tiles.immich.cloud`).
- The dump has to be plain SQL (`.sql` or `.sql.gz`), which is what Immich makes.
- On Windows the window is Edge or Chrome in app mode, on macOS and Linux it is a tab in the default browser. The program ends 10 to 20 seconds after the window is closed.

The paths can also be set in `BackupViewer-data\config.json` (relative to the program): `{"dump": "backups\\file.sql.gz", "media": "."}`

## Copying to other disks

The “Kopia zapasowa” (Backup copy) button in the sidebar, also linked on the start page, copies an Immich folder to one or more places at once:

1. Choose the source: the folder with `upload`, `library`, `thumbs` and `backups`, on a disk or in a network share.
2. Choose one or more targets. Each file is read once and written to all of them.
3. Choose how to copy, and start:
   - “Bezpieczne kopiowanie” (Safe copying), on by default, only adds files that are missing in the target. Nothing is overwritten or deleted; the page counts files that differ.
   - With it turned off, the program works like robocopy: files that differ from the source are overwritten. “Usuwaj też pliki, których nie ma już w źródle” (Also delete files that the source no longer has) then works like `/MIR`.
   - “Najpierw sprawdź” (Check first) shows what would happen and whether there is enough space before anything is copied. Without it, folders are compared while the copying already runs.

- To copy straight from the server, the server has to share the Immich folder on the network, for example with Samba (read-only access is enough). On Windows enter the address as `\\server\folder`; on macOS and Linux mount the share first and choose its folder. Copying from one disk to another needs no Samba.
- Files are compared by size and modification time, and equal ones are not copied again. An interrupted copy continues where it stopped.
- Deleting happens last, only when everything was copied, and only inside the top folders that the source has too. Other files on the disk stay.
- If one target fails, for example because its disk was unplugged, the others are still finished.
- You can close the window; the program keeps copying and ends afterwards.
- The program copies files and does not make a database dump. Immich writes one to `backups` every night by default; the page warns if the source has none.
- Links (symlinks, junctions) inside the source are not followed, the page lists them.

## Duplicates between accounts

Immich looks for duplicates within one account only. The “Duplikaty” (Duplicates) button in the sidebar finds identical files that more than one account has:

1. Enter the address of your Immich server and add an API key for each account (permissions `user.read`, `asset.read`, `asset.view`, `album.read`), then search. Or search the open backup, which needs no server.
2. Look through the pairs and mark each one “Zaznacz do połączenia” (Mark for joining) or “Pomiń” (Skip). This changes nothing yet.
3. Connect to the server over SSH, with a password or a private key. Check the files first, then join them. “Cofnij połączenie” (Undo) splits them into separate copies again.

The program finds the photos on the server by itself: directly on a Linux system, in a Docker or Podman container, or, when you connect to a Proxmox host, in an LXC container (also in Docker inside it). The user needs the right to write to the photo folder and to use the containers: root, a member of the `docker` group, or a user with `sudo` that asks for no password.

Joining turns the identical files into hard links: each account keeps its photo, albums and favorites, but the data is on the disk once. Deleting the photo in one account leaves it in the other. Immich's database is not touched.

Without SSH, download the script from the same page and run it yourself on the server, or inside the Immich container:

```
sh link-duplicates.sh          # compares the files and reports, changes nothing
sh link-duplicates.sh --link   # joins them
sh link-duplicates.sh --undo   # splits them into separate copies again
```

- Make a fresh backup first. Immich does not officially support this; it works because Immich never rewrites an original file in place.
- Both files have to be on the same file system and have the same owner and permissions. The script compares them byte by byte and skips those that differ.
- Joined files share one modification date. Immich uses it only for photos without a date of their own.
- Thumbnails, photos in the locked folder, the trash, external libraries and the video part of live photos are left alone.
- A backup that copies file by file stores the joined files separately, so it does not get smaller.
- The server changes only when you confirm joining or undoing. Searching and checking only read.
- API keys stay in memory until the program is closed, unless you tick “Zapamiętaj klucze” (Remember keys). They are then saved encrypted for your account, so a copied file is useless on another computer: with DPAPI on Windows, and with a key kept in the Keychain on macOS or in the password store on Linux (Secret Service: GNOME Keyring, KWallet, KeePassXC). On a Linux without a password store the keys are not saved. Other programs that run under your account could still decrypt them. The SSH password is never saved. `BackupViewer-data\duplicates.json` keeps the addresses, the SSH user name, the server's public key, your decisions and the list of joined files. On the first connection, compare the fingerprint of the server's key; the program refuses to log in if the key changes later.

## Changing the owner of photos

The “Zmiana właściciela” (Change owner) button in the sidebar, also linked on the start page, moves photos and videos from one account of a running Immich server to another, for example from a family account to your own:

1. Add an API key for both accounts. Permissions: `user.read`, `asset.read`, `asset.view`, `asset.download`, `asset.upload`, `asset.delete`, `album.read`, `person.read`.
2. Choose the photos by date, camera, album, person or type, and mark all of them or single ones.
3. Click “Przenieś zaznaczone” (Move) and confirm. “Cofnij ostatnie przeniesienie” (Undo) takes the last move back.

Immich cannot change the owner of a photo, so the program does it through Immich's own API and needs no SSH: it uploads the original to the other account, checks that Immich has received exactly the same file, and only then moves the old photo to the trash of its account. Files pass through the computer that runs the program and are not saved there.

- Kept: the original file, date, description, place, rating, tags, favorite, archive and the video part of live photos.
- Lost: albums of the old account, names of people, comments, stacks, and crops or rotations made in Immich. The other account recognizes faces anew.
- If the other account already has the same file, nothing is uploaded; its entry stays as it is, and the old photo goes to the trash.
- Undo works until the trash of the old account is emptied, by default after 30 days. Until then the moved photos take up twice the space. The program refuses to move anything when the trash is turned off on the server.
- Photos in the locked folder, the trash and external libraries are left alone.
- `BackupViewer-data\owner-moves.jsonl` lists what was moved, so that it can be undone later.

## Building

Needed: Go 1.26+, Node 24+, pnpm, git and bash (Git Bash on Windows).

```bash
./web/build.sh   # downloads Immich v4.0.1, makes its web app read-only, writes it to web/dist
go test .
GOOS=windows GOARCH=amd64 go build -tags nodynamic -trimpath -ldflags "-s -w -H windowsgui" -o BackupViewer.exe .
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -tags nodynamic -trimpath -ldflags "-s -w" -o BackupViewer .   # or GOOS=darwin
```

For working on the code: `go run . -dir /path/to/backup -no-window` prints the address instead of opening a window.

| File | What it does |
| --- | --- |
| `dump.go` | reads the tables from a `pg_dump` dump |
| `library.go` | builds the library and the index from them, knows the table names of older Immich versions |
| `paths.go` | looks for the backup and turns server paths into files on the drive |
| `api.go`, `media.go` | answer the web app the way the Immich server does, read only |
| `duplicates.go`, `duplicates.html` | the duplicates page: reads from the server or the backup, saves decisions |
| `owner.go`, `owner.html` | the owner page: moves photos between accounts through the Immich API |
| `clone.go`, `clone.html`, `disks_*.go` | the copy page: checks and copies a folder to several places |
| `ssh.go`, `find-photos.sh`, `link-duplicates.sh` | finding the photos on the server over SSH, and the script that joins them |
| `seal_*.go` | encrypts the saved API keys with the help of the system |
| `main.go`, `window_*.go`, `start.html` | the program, its window and the start page |
| `web/patch.mjs` | changes to the Immich web app |

## License

[AGPL-3.0](LICENSE). Anyone may use the program for free, privately and commercially, and may also change and distribute it. Whoever passes the program on, changed or not, has to keep the same license and make the source code available.

The interface is a modified version of the [Immich 4.0.1](https://github.com/immich-app/immich/tree/v4.0.1) interface (AGPL-3.0). The HEIC decoder contains [imazen/heic](https://github.com/imazen/heic) (AGPL-3.0). The program shows the licenses of the other libraries under the link “Licencje i kod źródłowy” (Licenses and source code). The FUTO Backups component is removed during the build, because it has a different license.

The project is not affiliated with the Immich team or FUTO. The name Immich only says what the program works with. The program's own icon is in `web/brand`; after changing it, refresh the exe resources: `go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64`.
