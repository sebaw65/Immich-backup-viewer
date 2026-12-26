# Backup Viewer for Immich

Ogląda backup [Immicha](https://immich.app) (foldery ze zdjęciami + zrzut bazy) w oryginalnym interfejsie Immicha. Jeden plik `.exe`, bez serwera, Dockera i Postgresa.

## Użycie

1. Połóż `BackupViewer.exe` obok backupu, na przykład:

   ```
   E:\backup\
     BackupViewer.exe
     library\  upload\  thumbs\  encoded-video\  profile\
     backups\immich-db-backup-….sql.gz
   ```

2. Uruchom go. Program sam znajdzie najnowszy zrzut i folder ze zdjęciami. Jeśli mu się nie uda, zapyta o ścieżki. Inny backup wybierzesz później w menu konta: „Zmień użytkownika” → „Otwórz inny backup”.

Windows może ostrzec przed nieznanym wydawcą, bo plik nie jest podpisany: „Więcej informacji” → „Uruchom mimo to”.

## Co warto wiedzieć

- Zdjęcia i zrzut są otwierane tylko do odczytu. Program zapisuje wyłącznie w folderze `BackupViewer-data` obok exe (indeks, brakujące miniatury, profil okna, `log.txt`). Można go usunąć, powstanie od nowa.
- Obok zrzutu potrzebne są pliki. Bez `thumbs` miniatury zdjęć powstają z oryginałów (JPEG, PNG, WebP, HEIC, TIFF), a filmy i RAW-y zostają bez miniatur.
- Nie ma logowania: kto ma dysk, ten obejrzy zdjęcia. Folder zablokowany pyta o PIN z Immicha, ale same pliki na dysku nie są zaszyfrowane.
- Zdjęcia z bibliotek zewnętrznych (external libraries) widać tylko wtedy, gdy ich foldery też leżą w backupie.
- Nie działa wyszukiwanie po treści zdjęcia. Mapa pobiera kafelki z internetu (`tiles.immich.cloud`).
- Zrzut musi być zwykłym SQL (`.sql` lub `.sql.gz`), taki robi Immich.
- Okno to Edge albo Chrome w trybie aplikacji. Program kończy się kilkanaście sekund po jego zamknięciu.

Ścieżki można też wpisać w `BackupViewer-data\config.json` (względem exe): `{"dump": "backups\\plik.sql.gz", "media": "."}`

## Budowanie

Potrzebne: Go 1.26+, Node 24+, pnpm, git i bash (na Windowsie Git Bash).

```bash
./web/build.sh   # pobiera Immicha v4.0.1, robi z frontu wersję tylko do odczytu, zapisuje w web/dist
go test .
GOOS=windows GOARCH=amd64 go build -tags nodynamic -trimpath -ldflags "-s -w -H windowsgui" -o BackupViewer.exe .
```

Do pracy nad kodem: `go run . -dir /ścieżka/do/backupu -no-window` wypisuje adres zamiast otwierać okno.

| Plik | Co robi |
| --- | --- |
| `dump.go` | czyta tabele ze zrzutu `pg_dump` |
| `library.go` | składa z nich bibliotekę i indeks, zna nazwy tabel ze starszych wersji Immicha |
| `paths.go` | szuka backupu i zamienia ścieżki z serwera na pliki na dysku |
| `api.go`, `media.go` | odpowiadają frontowi tak jak serwer Immicha, tylko do odczytu |
| `main.go`, `window_*.go`, `start.html` | program, okno i strona startowa |
| `web/patch.mjs` | zmiany we froncie Immicha |

## Licencja

[AGPL-3.0](LICENSE). Każdy może używać programu za darmo, prywatnie i komercyjnie, a także go zmieniać i rozpowszechniać. Kto przekazuje program dalej, także zmieniony, musi zachować tę samą licencję i udostępnić kod źródłowy.

Interfejs to zmieniona wersja interfejsu [Immicha 4.0.1](https://github.com/immich-app/immich/tree/v4.0.1) (AGPL-3.0). Dekoder HEIC zawiera [imazen/heic](https://github.com/imazen/heic) (AGPL-3.0). Licencje pozostałych bibliotek pokazuje program pod linkiem „Licencje i kod źródłowy”. Komponent FUTO Backups jest usuwany podczas budowania, bo ma inną licencję.

Projekt nie jest powiązany z zespołem Immicha ani z FUTO. Nazwa Immich mówi tylko, z czym program działa. Własna ikona leży w `web/brand`; po jej zmianie trzeba odświeżyć zasoby exe: `go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64`.
