# Changelog

Notable changes in each release of Backup Viewer for Immich. The newest release is at the top.

## [1.1.0] - 2027-01-02

### Added

- **Copying backups.** The new “Kopia zapasowa” (Backup copy) page copies an Immich folder from a disk or a network share to one or more places at once. By default it only adds missing files. Overwriting changed files and deleting files that the source no longer has are separate options. An interrupted copy continues where it stopped.
- **Duplicates between accounts.** The new “Duplikaty” (Duplicates) page finds identical files that several Immich accounts store, on a running server or in the open backup. Over SSH it can join them on the server with hard links, so the data is on the disk once while each account keeps its own photo. Joining can be undone.
- **Changing the owner of photos.** The new “Zmiana właściciela” (Change owner) page moves photos and videos from one account of a running Immich server to another. The old copies go to the trash, and the last move can be undone until that trash is emptied.
- **macOS and Linux.** The program is now also built for macOS 12 or newer (Intel and Apple processors) and Linux (x64 and arm64).
- **Saved API keys.** Optional and always encrypted: with DPAPI on Windows, the Keychain on macOS, or the password store on Linux. The SSH password is never saved.

### Changed

- The list of missing files in a downloaded ZIP is now called `MISSING_FILES.txt` instead of `BRAKUJACE_PLIKI.txt`.

### Good to know

- Opening a backup is still strictly read-only. Only the three new pages can change anything, and only after you start it there.
- Make a fresh backup before you join duplicates or change the owner of photos. Immich does not officially support joining files with hard links.
- Changing the owner does not carry over albums of the old account, names of people, comments, stacks, and crops or rotations made in Immich. Moved photos take up twice the space until the trash is emptied. Moving thousands of photos at once and very large videos have not been tested yet.
- The program copies files and does not make a database dump. Immich writes one to `backups` every night by default.

## [1.0.0] - 2027-01-01

First public release.

- Opens an Immich backup (photo folders and the database dump) in Immich's own interface, with no server and strictly read-only.
- A single file for Windows.
- Tested on a real backup from Immich 2.5.6.

[1.1.0]: https://github.com/sebaw65/Immich-backup-viewer/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/sebaw65/Immich-backup-viewer/releases/tag/v1.0.0
