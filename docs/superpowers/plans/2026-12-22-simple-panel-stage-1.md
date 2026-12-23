# simple-panel, etap 1: plan budowy

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Czysty Debian 13 po jednym poleceniu staje się serwerem z publicznie dostępnym panelem do zarządzania stronami, bazami, certyfikatami, cronem, firewallem i kopiami.

**Architecture:** Jeden program w Go w dwóch rolach: `serve` (WWW, użytkownik `simple-panel`, SQLite) i `agent` (root, stała lista operacji na gnieździe Unix). Baza `serve` jest źródłem prawdy; do agenta trafia zawsze pełny opis strony, a agent doprowadza system do tego stanu i zapisuje ostatnio zastosowany opis u siebie. nginx stoi przed panelem i stronami, każda strona ma własny proces PHP-FPM.

**Tech Stack:** Go 1.27, `modernc.org/sqlite`, `golang.org/x/{crypto,net,sys}`, `rsc.io/qr`, `html/template`, htmx 2.0.11, Tabler 1.8.5, nfpm, Lima (testy na Debianie 13).

**Spec:** `docs/superpowers/specs/2026-12-22-simple-panel-design.md`

## Global Constraints

- Tylko Debian 13 (`trixie`), amd64 i arm64, minimum 2 GB RAM.
- Interfejs, komunikaty i komentarze w kodzie po angielsku.
- Bez npm i bez etapu budowania frontendu. Poza pakietami z „Tech Stack” nowa zależność wymaga uzasadnienia w opisie commita.
- `serve` nie ma roota ani `sudo`. Agent nie ma operacji „wykonaj polecenie” ani „zapisz plik pod ścieżką”.
- Dane z żądań nigdy nie trafiają do powłoki: tylko `sysrun.Runner` z listą argumentów. `sh -c` jest zakazane w całym repo poza `cron-run` (działa jako użytkownik strony).
- Root nie otwiera ścieżek wewnątrz `/var/www/<domena>`. Robi to proces potomny z uprawnieniami strony.
- Każda zmiana nginx przechodzi `nginx -t` przed przeładowaniem, a przy błędzie wracają poprzednie pliki.
- Kod z `~/AI/berth` (MIT) kopiujemy, nigdy nie zmieniamy tamtego repo ani nie uruchamiamy `berth`.
- Bramka: hasło losowe, min. 24 znaki, SHA-512 crypt. Konto: Argon2id i obowiązkowe TOTP. Link startowy ważny 30 minut. Panel na porcie 8443.
- Ścieżki: strony `/var/www/<domena>`, logi `/var/log/simple-panel/sites/<domena>/`, konfiguracja `/etc/simple-panel/`, stan `/var/lib/simple-panel/`, gniazdo `/run/simple-panel/agent.sock`.

## Review Focus

1. DNS domeny nie wskazuje jeszcze na serwer: strona działa z certyfikatem samopodpisanym, komunikat mówi, jaki adres zwraca DNS, a panel nie ponawia prób tak, żeby wyczerpać limity Let's Encrypt (zadanie 14).
2. `unattended-upgrades` trzyma blokadę apt, gdy ktoś instaluje wersję PHP: zadanie czeka i pokazuje to w postępie, zamiast zgłosić błąd (zadanie 7).
3. Domena wpisana jako `Żółw.PL.` albo z `https://`: panel zapisuje `xn--w-uga1v8h.pl` albo podaje zrozumiały błąd (zadanie 2).
4. Ta sama domena jako alias innej strony: odmowa przed jakąkolwiek zmianą na serwerze, bez względu na wielkość liter; to samo dla `www.`, które formularz domyślnie dodaje jako alias (zadanie 9).
5. Restart serwera lub panelu w trakcie zadania: po starcie zadanie ma stan `interrupted`, ponowienie doprowadza stronę do poprawnego stanu, a pozostałe strony działają cały czas (zadanie 6 i 8).

## Układ repo

| Ścieżka | Odpowiedzialność |
|---|---|
| `cmd/simple-panel/` | podpolecenia: `serve`, `agent`, `setup`, `ssh confirm`, `access reset`, `user reset`, `backup setup/run/restore/retention`, `cron-run`, `fsop`, `hook post-dpkg` |
| `internal/ident/` | typy sprawdzane przy tworzeniu i przy odczycie JSON |
| `internal/sysrun/` | uruchamianie programów, atomowy zapis plików, wycofywanie zmian |
| `internal/api/` | nazwy operacji i typy żądań wspólne dla `serve` i `agent` |
| `internal/rpc/` | protokół na gnieździe, kontrola nadawcy |
| `internal/agent/` | jeden plik na obszar: `site.go`, `nginx.go`, `fpm.go`, `tls.go`, `db.go`, `cron.go`, `sshkeys.go`, `logs.go`, `firewall.go`, `backup.go`, `server.go` |
| `internal/apt/` | repozytoria z przypiętymi kluczami, instalacja, aktualizacje |
| `internal/setup/` | kroki instalatora |
| `internal/store/` | SQLite i migracje |
| `internal/auth/` | hasła, TOTP, sesje, limity prób |
| `internal/jobs/` | kolejka zadań |
| `internal/web/` | obsługa HTTP, `templates/`, `static/` |
| `packaging/`, `install.sh`, `scripts/` | pakiet deb, usługi systemd, repozytorium apt, podmiana bibliotek frontendu |
| `test/vm/` | testy na prawdziwym Debianie 13 (build tag `vm`) |

Każde zadanie kończy się `make check` (gofmt, `go vet`, testy jednostkowe, `govulncheck`, shellcheck) i commitem. Testy `vm` kompilują się na Macu i działają jako root wewnątrz maszyny: `make vm-test RUN=TestName`.

---

# Kamień 1: od pustego repo do pierwszego ekranu

### Task 1: Szkielet i maszyna testowa

**Files:** Create `go.mod` (`github.com/robsonek/simple-panel`), `cmd/simple-panel/main.go`, `Makefile`, `.github/workflows/ci.yml`, `.gitignore`, `LICENSE` (MIT), `test/vm/lima.yaml`, `test/vm/run.sh`, `test/vm/smoke_test.go`

**Interfaces:** Produces: `make check`, `make vm-base`, `make vm-test RUN=...`, zmienna `main.version` ustawiana przez `-ldflags`.

- [ ] **Step 1:** Lima 2.3.1 jest już zainstalowana. Docker nie zastępuje maszyny: jądro Docker Desktop nie obsługuje ACL na gniazdach w `/run`, na których opiera się zadanie 8. `lima.yaml` (na podstawie `template:debian-13`): oficjalny obraz chmurowy Debiana 13 z przypiętą sumą, arm64, 2 CPU, 2 GB RAM, bez montowania katalogu domowego.
- [ ] **Step 2:** Napisz `TestSmokeIsCleanDebian13` (tag `vm`): `/etc/os-release` ma `VERSION_CODENAME=trixie`, `os.Geteuid()==0`, `systemctl is-system-running` zwraca `running` albo `degraded`.
- [ ] **Step 3:** `run.sh`: maszyna bazowa zostaje zatrzymana i nietknięta, każde uruchomienie testów dostaje jej klon, który jest usuwany po sukcesie, a po porażce zostaje i skrypt wypisuje, jak do niego wejść. Niezależne testy idą równolegle, najwyżej na dwóch klonach naraz (Mac ma 16 GB RAM). Usuwa tylko maszyny o nazwie `sp-test-*`.
- [ ] **Step 4:** `make vm-test RUN=TestSmokeIsCleanDebian13`. Oczekiwane: `PASS`.
- [ ] **Step 5:** CI na GitHub Actions: `make check` przy każdej zmianie, `govulncheck` dodatkowo codziennie. Commit `chore: project skeleton and Debian 13 test VM`.

### Task 2: Typy, których nie da się utworzyć z błędną wartością

**Files:** Create `internal/ident/{domain,siteuser,dbname,php,port,cron,publicdir,proxy,sshkey}.go` i testy obok

**Interfaces:** Produces: `Domain`, `SiteUser`, `DBName`, `PHPVersion`, `Port`, `CronExpr`, `PublicDir`, `ProxyTarget`, `SSHKey`. Każdy ma `ParseX(string) (X, error)`, `String()`, `MarshalJSON` i `UnmarshalJSON`, który woła `ParseX`. Dzięki temu agent sprawdza każde żądanie już przy dekodowaniu. Ponadto `DeriveSiteUser(Domain) SiteUser` i `(PHPVersion) EOL() time.Time`.

- [ ] **Step 1:** Testy tabelowe. Najważniejsze przypadki:

```go
{"Żółw.PL.", "xn--w-uga1v8h.pl", true}, {"example.com", "example.com", true},
{"https://example.com", "", false}, {"a..b", "", false}, {"localhost", "", false},
{"ex ample.com", "", false}, {"example.com\nserver_name x", "", false}, {"../etc", "", false},
```

Pozostałe reguły do pokrycia testami:
  - `SiteUser`: `^sp_[a-z0-9_]{1,20}_[0-9a-f]{6}$`; `DeriveSiteUser` daje różne wyniki dla dwóch długich domen o tym samym początku i zawsze najwyżej 32 znaki.
  - `DBName`: `^[a-z][a-z0-9_]{0,47}$`, odmowa dla `mysql`, `sys`, `information_schema`, `performance_schema`.
  - `PHPVersion`: tylko `7.4 8.0 8.1 8.2 8.3 8.4 8.5 8.6`; `EOL()` dla 8.2 to `2026-12-31`, 8.3 `2027-12-31`, 8.4 `2028-12-31`.
  - `PublicDir`: ścieżka względna, bez `..`, `~`, białych znaków i początkowego `/`; `""`, `public` i `current/public` są poprawne.
  - `ProxyTarget`: `http` lub `https`, host i port; odmowa dla adresów link-local (`169.254.0.0/16`, `fe80::/10`) i danych logowania w adresie.
  - `CronExpr`: pięć pól albo `@hourly`, `@daily`, `@weekly`, `@monthly`; odmowa dla `@reboot` i znaków sterujących.
  - `SSHKey`: tylko `ssh-ed25519`, `ecdsa-sha2-*`, `sk-*` i RSA od 3072 bitów; opcje przed kluczem (`command="..."`) to błąd; `String()` składa linię od nowa z przetworzonego klucza.
- [ ] **Step 2:** `go test ./internal/ident/`. Oczekiwane: FAIL (brak typów).
- [ ] **Step 3:** Zaimplementuj. IDN przez `golang.org/x/net/idna` (profil `Lookup`), klucze przez `golang.org/x/crypto/ssh`. Dodaj `FuzzDomainJSON`: wartość, która przeszła, nie zawiera bajtów poza `[a-z0-9.-]`.
- [ ] **Step 4:** Testy przechodzą, `go test -fuzz=FuzzDomainJSON -fuzztime=20s ./internal/ident/` bez błędu. Commit `feat(ident): validated identifier types`.

### Task 3: Uruchamianie programów i bezpieczny zapis

**Files:** Create `internal/sysrun/{run,write,txn,asuser}.go` i testy, `internal/sysrun/sysruntest/fake.go`, `cmd/simple-panel/fsop.go`

**Interfaces:** Produces:

```go
type Cred struct{ UID, GID uint32 }
type Cmd struct{ Path string; Args, Env []string; Stdin io.Reader; Stdout io.Writer; As *Cred }
type Result struct{ Stdout, Stderr string }
type ExitError struct{ Cmd string; Code int; Stderr string }
type Runner interface{ Run(ctx context.Context, c Cmd) (Result, error) }
func WriteFile(path string, data []byte, mode fs.FileMode, uid, gid int) error
type Txn struct{ /* … */ }
func (t *Txn) Write(path string, data []byte, mode fs.FileMode) error
func (t *Txn) Remove(path string) error
func (t *Txn) Rollback() error
type SiteFS struct{ /* … */ } // operacje przez `simple-panel fsop` z uprawnieniami strony
func (s SiteFS) MkdirAll(ctx context.Context, rel string, mode fs.FileMode) error
func (s SiteFS) WriteFile(ctx context.Context, rel string, data []byte, mode fs.FileMode) error
func (s SiteFS) ReadTail(ctx context.Context, rel string, maxBytes int64) ([]byte, error)
```

- [ ] **Step 1:** Testy: argument `"; touch /tmp/x"` dociera do programu dosłownie; środowisko dziecka zawiera tylko `PATH`, `LANG=C.UTF-8` i jawnie podane `Env`; kod wyjścia różny od zera daje `*ExitError`; sekret z `Stdin` nie pojawia się w treści błędu; `WriteFile` przy błędzie zapisu zostawia stary plik bez zmian; `Txn.Rollback` przywraca zmienione pliki, usuwa nowe i odtwarza usunięte.
- [ ] **Step 2:** Test `vm` `TestSiteFSCannotEscape`: w katalogu strony leży dowiązanie `x -> /etc/shadow`; `ReadTail("x")` i `WriteFile("x")` kończą się błędem, a `/etc/shadow` ma tę samą sumę co przed testem.
- [ ] **Step 3:** Uruchom oba, potwierdź FAIL.
- [ ] **Step 4:** Zaimplementuj. Zapis atomowy: plik tymczasowy w tym samym katalogu, `fsync`, `rename`. `fsop` używa `os.OpenRoot` i działa z UID i GID strony, bez dodatkowych grup. `Fake` w `sysruntest` zapisuje wywołania i zwraca zaprogramowane odpowiedzi.
- [ ] **Step 5:** Testy przechodzą. Commit `feat(sysrun): argv-only execution, atomic writes, rollback`.

### Task 4: Gniazdo między panelem a agentem

**Files:** Create `internal/rpc/{server,client,peercred_linux}.go` i testy, `internal/api/api.go`, `cmd/simple-panel/agent.go`

**Interfaces:** Produces:

```go
type Progress func(msg string)
type Error struct{ Code, Message string } // Code: "invalid", "conflict", "failed", "unknown_op"
func NewServer(allowedUID uint32, log *slog.Logger) *Server
func Handle[Req, Resp any](s *Server, op string, h func(context.Context, Req, Progress) (Resp, error))
func (s *Server) Serve(ctx context.Context, ln net.Listener) error
func Call[Req, Resp any](ctx context.Context, c *Client, op string, req Req, p Progress) (Resp, error)
```

Protokół: jedno połączenie na żądanie, linie JSON; żądanie `{"op","req"}`, odpowiedzi `{"progress"}` i na końcu `{"result"}` albo `{"error"}`. Limit żądania 1 MiB, nieznane pola to błąd `invalid`.

- [ ] **Step 1:** Testy: postęp przychodzi w kolejności przed wynikiem; nieznana operacja daje `unknown_op`; dodatkowe pole i żądanie ponad 1 MiB dają `invalid`; błędna domena w żądaniu daje `invalid`, a procedura nie zostaje wywołana; `panic` w procedurze daje `failed`, a serwer działa dalej; operacje zmieniające stan wykonują się po kolei, odczyty równolegle.
- [ ] **Step 2:** Test `vm` `TestAgentRejectsOtherUsers`: połączenie jako `nobody` jest zamykane bez odpowiedzi nawet przy gnieździe z prawami 0666, a jako `simple-panel` działa.
- [ ] **Step 3:** FAIL, implementacja (`SO_PEERCRED`), PASS. Dodaj `FuzzServerRequest` (20 s bez `panic`). Commit `feat(rpc): typed agent protocol with peer check`.

### Task 5: Baza, konta i logowanie

**Files:** Create `internal/store/{store,migrate,users,sites,jobs,audit}.go`, `internal/store/migrations/001_init.sql`, `internal/auth/{password,totp,session,limiter,setuptoken}.go` i testy

**Interfaces:** Produces: `store.Open(path string) (*Store, error)`; `auth.HashPassword(string) (string, error)`; `auth.VerifyPassword(hash, pw string) bool`; `auth.TOTP{Secret []byte}` z `Verify(code string, now time.Time, lastStep int64) (step int64, ok bool)`; `auth.Service` z `Login`, `Reauth`, `Logout`, `SessionFromRequest`, `CreateSetupToken`, `RedeemSetupToken`. Tabele: `users`, `recovery_codes`, `sessions`, `setup_tokens`, `sites`, `databases`, `cron_jobs`, `ssh_keys`, `firewall_rules`, `jobs`, `job_log`, `audit`, `settings`.

- [ ] **Step 1:** Testy: wektory RFC 6238 dla SHA-1; ten sam kod TOTP nie przechodzi dwa razy; tolerancja to jeden krok wstecz i w przód; kod zapasowy działa raz; link startowy działa raz i wygasa po 30 minutach; po 5 błędach logowania z jednego adresu lub na jedno konto następuje przerwa 15 minut; odpowiedź na nieistniejące konto trwa podobnie długo jak na istniejące (weryfikacja atrapy skrótu); w bazie leżą skróty tokenów sesji, nie same tokeny; sesja wygasa po 60 minutach bezczynności i po 12 godzinach; zmiana hasła kasuje inne sesje.
- [ ] **Step 2:** FAIL, implementacja (Argon2id: 64 MiB, 3 iteracje, 2 wątki; SQLite w trybie WAL z `foreign_keys=ON`), PASS.
- [ ] **Step 3:** Commit `feat(auth): accounts, mandatory TOTP, sessions`.

### Task 6: Kolejka zadań i szkielet interfejsu

**Files:** Create `internal/jobs/jobs.go`, `internal/web/{server,middleware,login,setup,jobs,render}.go`, `internal/web/templates/*.html`, `internal/web/static/`, `web-vendor.lock`, `scripts/vendor-frontend.sh`, `cmd/simple-panel/serve.go` i testy

**Interfaces:** Consumes: zadania 4 i 5. Produces: `jobs.New(*store.Store, *rpc.Client) *Queue`; `(*Queue) Enqueue(ctx, op string, payload any, title string, actor int64) (jobID int64, err error)`; `(*Queue) Recover(ctx) error`; `web.New(Deps) http.Handler`; szablon bazowy z menu i komponent postępu `/jobs/{id}`.

- [ ] **Step 1:** `web-vendor.lock`: po jednej linii `nazwa wersja url sha256` dla htmx 2.0.11 i Tabler 1.8.5 (sam CSS i potrzebny JS). `scripts/vendor-frontend.sh update <nazwa> <wersja>` pobiera plik i zapisuje sumę, `verify` porównuje sumy i działa w `make check`. Test skryptu: zmieniony bajt w pliku powoduje błąd `verify`.
- [ ] **Step 2:** Zadanie CI raz dziennie sprawdza nowsze wersje i luki (OSV) dla pozycji z `web-vendor.lock` i otwiera pull request; niczego nie scala samo.
- [ ] **Step 3:** Testy `httptest`: bez sesji każda ścieżka poza logowaniem, linkiem startowym i plikami statycznymi przekierowuje na `/login`; pętla po wszystkich zarejestrowanych trasach pilnuje tego także dla przyszłych ekranów; żądanie `POST` z obcym `Origin` daje 403; odpowiedzi mają `Content-Security-Policy: default-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`; nazwa strony `<script>` w treści jest zakodowana; operacja oznaczona jako niszcząca bez świeżego kodu TOTP daje formularz ponownego potwierdzenia.
- [ ] **Step 4:** Testy kolejki: zadania idą pojedynczo; `Recover` zmienia `running` na `interrupted`; log zadania rośnie w trakcie; błąd agenta trafia do użytkownika jako `Message`, a szczegóły tylko do dziennika systemowego.
- [ ] **Step 5:** FAIL, implementacja, PASS. Ochrona CSRF przez `http.CrossOriginProtection`. Postęp: htmx odpytuje fragment co sekundę i przestaje po zakończeniu zadania. `htmx.config.allowEval=false`. Kod QR do TOTP z `rsc.io/qr`.
- [ ] **Step 6:** Commit `feat(web): login, first-run setup, job progress`.

### Task 7: Repozytoria i pakiety

**Files:** Create `internal/apt/{repo,install,origins}.go` i testy (podstawa: `berth/internal/apt/apt.go`, `berth/internal/provision/steps/autoupdates.go`)

**Interfaces:** Produces: `apt.Sury`, `apt.Nginx`, `apt.MariaDB` typu `Repo`; `EnsureRepo(ctx, r sysrun.Runner, repo Repo) error`; `Install(ctx, r sysrun.Runner, p rpc.Progress, pkgs ...string) error`; `RenderOrigins(repos []Repo) []byte`.

Wartości sprawdzone 2026-12-22 (wszystkie: `trixie`, amd64 i arm64):

| Repo | URI | Klucz | Dozwolone odciski | Origin |
|---|---|---|---|---|
| Sury | `https://packages.sury.org/php/` | `https://packages.sury.org/php/apt.gpg` | `15058500A0235D97F5D10063B188E2B695BD4743` | `deb.sury.org` |
| nginx mainline | `https://nginx.org/packages/mainline/debian/` | `https://nginx.org/keys/nginx_signing.key` | `8540A6F18833A80E9C1653A42FD21310B49F6B46` | `nginx` |
| MariaDB 12.3 | `https://dlm.mariadb.com/repo/mariadb-server/12.3/repo/debian/` | `https://mariadb.org/mariadb_release_signing_key.asc` | `177F4010FE56CA3336300305F1656F24C74CD1D8` | `MariaDB` |

Sprostowanie po przeglądzie: `45BEA3E5…` w pakiecie `debsuryorg-archive-keyring` to podklucz szyfrujący tego samego klucza, a nie drugi klucz repozytorium, więc przypinamy tylko klucz główny (ważny do 4 lutego 2028).

- [ ] **Step 1:** Testy: klucz spoza listy przerywa bez zapisania źródła; plik z dwoma kluczami, z których jeden jest dozwolony, daje pęk tylko z dozwolonym; źródło ma `Signed-By`; blokada apt powoduje czekanie z komunikatem `Waiting for another package operation to finish` i ponowienie, a inny błąd kończy od razu; `RenderOrigins` zawiera wszystkie trzy repozytoria i wyklucza metapakiety bez wersji (`php`, `php-*`), jak w `berth`.
- [ ] **Step 2:** Test `vm` `TestReposInstall`: `php8.4-fpm`, `nginx` i `mariadb-server` instalują się, a `apt-cache policy` pokazuje źródło z tabeli; `unattended-upgrade --dry-run --debug` wymienia wszystkie trzy jako dozwolone.
- [ ] **Step 3:** FAIL, implementacja, PASS. Commit `feat(apt): pinned upstream repositories`.

### Task 8: Strona na serwerze

**Files:** Create `internal/api/site.go`, `internal/agent/{site,nginx,fpm}.go`, `internal/agent/templates/{nginx.conf,site.conf,fpm.conf,fpm.service}.tmpl` i testy z plikami wzorcowymi, `test/vm/site_test.go`

**Interfaces:** Consumes: zadania 2, 3, 4, 7. Produces:

```go
type SiteSpec struct {
  Domain ident.Domain; User ident.SiteUser; Kind SiteKind // "php", "static", "proxy"
  Aliases []ident.Domain; PublicDir ident.PublicDir; Enabled bool
  PHP *PHPSpec; Proxy *ident.ProxyTarget; Access AccessSpec; TLS TLSSpec
}
type PHPSpec struct { Version ident.PHPVersion; Preset string; MemoryMB, UploadMB, MaxExecSec, MaxInputVars, MaxChildren int }
type SiteState struct { Exists bool; Drift []string; Attention string }
const OpSiteApply, OpSiteDelete, OpSiteStatus = "site.apply", "site.delete", "site.status"
```

`AccessSpec` i `TLSSpec` powstają tu puste; pola dodają zadania 14 i 18.

Decyzje:
- nginx działa z własnym plikiem głównym `/etc/simple-panel/nginx/nginx.conf`, wskazanym w dodatku do usługi systemd. Plików z pakietu nginx.org nie zmieniamy, więc `dpkg` nigdy nie wstrzyma aktualizacji nginx z powodu konfliktu.
- Usługa `sp-fpm-<user>.service`: `User=` i `Group=` strony, `ExecStart=/usr/sbin/php-fpm<wersja> --nodaemonize --fpm-config /etc/simple-panel/fpm/<user>.conf`, gniazdo `/run/sp-fpm-<user>/fpm.sock` z `listen.acl_users = www-data`, `pm = ondemand`. Sprawdzone 2026-12-22 na Debianie 13: proces główny działa jako użytkownik strony, `www-data` łączy się z gniazdem, a inna strona dostaje odmowę, także po przeładowaniu (`SIGUSR2`) wywołanym przez użytkownika strony. `error_log` musi wskazywać plik, bo z `/dev/stderr` FPM pod systemd nie startuje. Domyślne usługi `php<wersja>-fpm` są zamaskowane.
- Katalog strony ma prawa 0710, właściciela strony i grupę `www-data`. `/var/www` należy do roota.
- `/etc/nginx/simple-panel.d/<domena>/*.conf` jest dołączany do bloku strony, jeśli istnieje. Panel nigdy tam nie pisze.
- Nieznana domena dostaje zamknięcie połączenia (`return 444`, `ssl_reject_handshake on`).
- Agent zapisuje ostatni opis w `/etc/simple-panel/sites/<domena>.json`. `site.status` porównuje pliki na dysku z tym, co wynika z opisu.

- [ ] **Step 1:** Testy wzorcowe konfiguracji: PHP ogólne, WordPress, Laravel, statyczna, proxy (z WebSocket), strona wyłączona (503). Preset WordPress blokuje PHP w `wp-content/uploads`, każdy preset PHP blokuje ukryte pliki poza `.well-known`.
- [ ] **Step 2:** Test wycofania: gdy `nginx -t` zwraca błąd, wszystkie pliki wracają do poprzedniej treści, przeładowanie nie następuje, a błąd zawiera treść z nginx.
- [ ] **Step 3:** Testy `vm`: `TestTwoSitesTwoPHPVersions` (8.3 i 8.5 odpowiadają właściwą wersją); `TestSitesAreIsolated` (z PHP strony A nie da się odczytać plików B, połączyć z gniazdem B ani wylistować `/var/www`; procesy główne są różne); `TestApplyIsIdempotent` (drugie wywołanie nie restartuje usług); `TestInterruptedApplyRecovers` (agent zabity w trakcie, ponowienie daje działającą stronę, druga strona odpowiada przez cały czas); `TestDeleteRemovesEverything` (brak użytkownika, usługi, plików i konfiguracji; pozostałe strony działają).
- [ ] **Step 4:** FAIL, implementacja, PASS. Commit `feat(agent): sites with per-site PHP-FPM`.

### Task 9: Ekran stron

**Files:** Create `internal/web/sites.go`, `internal/web/templates/sites_{list,new,show}.html` i testy; Modify `internal/store/sites.go`

**Interfaces:** Consumes: `jobs.Queue.Enqueue`, `api.SiteSpec`. Produces: `(*store.Store) CreateSite(ctx, api.SiteSpec) error` zwracające `store.ErrDomainTaken`; układ strony szczegółów z zakładkami, do którego kolejne zadania dokładają swoje.

- [ ] **Step 1:** Testy: dodanie strony tworzy zadanie i przenosi na ekran postępu; domena lub alias zajęty przez inną stronę (jako domena albo alias, bez względu na wielkość liter) daje błąd przy polu i nie tworzy zadania; formularz domyślnie proponuje alias `www.`, a dla subdomen nie; błąd wpisu pokazuje się przy właściwym polu i nie kasuje pozostałych; usunięcie wymaga kodu TOTP i przepisania domeny; nieudane zadanie oznacza stronę `needs attention` z opisem i przyciskiem ponowienia.
- [ ] **Step 2:** FAIL, implementacja, PASS.
- [ ] **Step 3:** Uruchom panel w maszynie testowej (`make vm-dev`, przekierowany port), dodaj w przeglądarce po jednej stronie każdego rodzaju. Zapisz zrzuty listy, formularza i postępu, w jasnym i ciemnym motywie oraz na szerokości telefonu.
- [ ] **Step 4:** Commit `feat(web): sites screen with live progress`.

**Punkt decyzji:** pokaż zrzuty właścicielowi. Tu rozstrzyga się, czy zostajemy przy htmx. Dalsze zadania czekają na jego odpowiedź.

---

# Kamień 2: prawdziwa instalacja

### Task 10: Pakiet i usługi

**Files:** Create `packaging/nfpm.yaml`, `packaging/{simple-panel.service,simple-panel-agent.service,simple-panel-agent.socket}`, `packaging/{postinst,prerm,postrm}`, `test/vm/package_test.go`

**Interfaces:** Produces: `make deb ARCH=arm64|amd64` daje `dist/simple-panel_<wersja>_<arch>.deb`.

- [ ] **Step 1:** Testy `vm`: `serve` działa jako `simple-panel`, ma puste uprawnienia (`CapEff: 0`) i nie zapisze niczego poza `/var/lib/simple-panel`; zatrzymanie obu usług nie przerywa działania stron; aktualizacja pakietu do wyższej wersji zachowuje bazę i nie restartuje nginx ani `sp-fpm-*`; `apt remove` zostawia strony działające; `systemd-analyze security simple-panel` daje wynik poniżej 2.0.
- [ ] **Step 2:** FAIL, implementacja (`NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, `RestrictAddressFamilies`, `SystemCallFilter=@system-service`; agent dostaje te ograniczenia, które nie przeszkadzają w zarządzaniu systemem), PASS.
- [ ] **Step 3:** Commit `feat(packaging): deb package and hardened units`.

### Task 11: `simple-panel setup`

**Files:** Create `internal/setup/{setup,preflight,base,panelvhost,firewall,fail2ban,updates,admin}.go`, szablony w `internal/setup/templates/`, `cmd/simple-panel/{setup,ssh,access,user}.go`, `test/vm/setup_test.go`

**Interfaces:** Produces: `setup [--domain] --email --admin-key [--admin-user admin] --non-interactive`; `ssh confirm`; `access reset`; `access allow <cidr>...` i `access allow --any` (opcjonalna lista adresów wpuszczanych do panelu); `user reset <login>`.

- [ ] **Step 1:** Testy kontroli wstępnej: odmowa z konkretnym powodem dla innego systemu, kontenera, RAM poniżej 1,9 GB, zajętych portów 80, 443, 8443 lub 3306, zainstalowanego nginx, MariaDB lub Apache oraz śladów `berth`, CloudPanel i HestiaCP. Odmowa następuje przed pierwszą zmianą.
- [ ] **Step 2:** Test `vm` `TestSetupFromScratch`: po instalacji `https://<ip>:8443/` bez hasła bramki daje 401, także dla `/static/`, `/login` i nieistniejącej ścieżki, a w dzienniku `serve` nie ma śladu tych żądań; z hasłem i linkiem startowym powstaje konto z TOTP; ponowne `setup` niczego nie zmienia; bez `--domain` panel ma certyfikat samopodpisany, a instalator wypisuje jego odcisk SHA-256 zgodny z tym, co widzi klient; po `access allow 192.0.2.0/24` żądanie z innego adresu dostaje 403 przed pytaniem o hasło; na zewnątrz otwarte są tylko porty 22, 80, 443 (TCP i UDP) oraz 8443.
- [ ] **Step 3:** Test `vm` `TestSSHConfirm`: przed potwierdzeniem hasła działają i panel pokazuje ostrzeżenie; `ssh confirm` z konsoli lub z sesji otwartej hasłem odmawia; z sesji otwartej kluczem wyłącza hasła i logowanie roota, co potwierdza `sshd -T` także przy obecnym `50-cloud-init.conf`; hasło awaryjne działa w konsoli.
- [ ] **Step 4:** Test `vm` `TestFail2ban`: 5 błędów bramki albo 5 błędów logowania blokuje adres na portach 22 i 8443, ale nie na 443; błędy w logach stron nie blokują nikogo.
- [ ] **Step 5:** FAIL, implementacja, PASS. Bramka: `auth_basic` na poziomie całego serwera nginx, `limit_req` 10 żądań na sekundę, przekazanie do `serve` przez gniazdo Unix. Dla `ssh confirm`: `ExposeAuthInfo yes` i `env_keep` dla `SSH_USER_AUTH` w sudoers. Pakiety dodatkowe: `ufw fail2ban certbot restic cron unattended-upgrades`.
- [ ] **Step 6:** Commit `feat(setup): one-command server setup`.

### Task 12: Instalator i repozytorium pakietów

**Files:** Create `install.sh`, `scripts/{build-repo,release}.sh`, `docs/releasing.md`, `test/vm/install_test.go`

**Interfaces:** Consumes: `make deb`. Produces: katalog `dist/repo/` ze statycznym repozytorium apt gotowym do wystawienia pod dowolnym adresem (`SP_REPO_URL`).

- [ ] **Step 1:** Testy: `shellcheck install.sh`; obcięty w dowolnym miejscu skrypt (pętla co 100 bajtów) nie wykonuje żadnego polecenia; zły odcisk klucza przerywa instalację przed `apt-get install`.
- [ ] **Step 2:** Test `vm` `TestInstallFromLocalRepo`: `curl … | bash -s -- <flagi>` z repozytorium wystawionego lokalnie daje działający panel; nowsza wersja w repozytorium instaluje się przez `unattended-upgrade`; pakiet z podmienioną zawartością zostaje odrzucony przez apt.
- [ ] **Step 3:** FAIL, implementacja, PASS. Repozytorium buduje się w kontenerze `debian:13` (`apt-ftparchive`), a podpisuje na komputerze właściciela kluczem GPG, którego nie ma w CI ani na serwerze z pakietami. Test używa osobnego klucza tymczasowego.
- [ ] **Step 4:** `docs/releasing.md`: utworzenie klucza, jego kopia offline, wydanie, wycofanie wydania. Commit `feat(install): one-line installer and signed apt repo`.

---

# Kamień 3: funkcje

Każde zadanie obejmuje operacje agenta, ekran i wpis w dzienniku zdarzeń. Pętla po trasach z zadania 6 sprawdza logowanie dla nowych ekranów automatycznie.

### Task 13: Wersje i ustawienia PHP

**Files:** Create `internal/agent/phpver.go`, `internal/web/php.go`, `cmd/simple-panel/hook.go`, `packaging/99simple-panel-apt`, testy i `test/vm/php_test.go`

**Interfaces:** Produces: `OpPHPList`, `OpPHPInstall`, `OpPHPRemove` = `"php.list"`, `"php.install"`, `"php.remove"`.

- [ ] **Step 1:** Testy: domyślna wersja 8.4; wersja po dacie `EOL()` ma ostrzeżenie; nie da się usunąć wersji używanej przez stronę, a błąd wymienia te strony; zakresy: `MemoryMB` 64–4096, `UploadMB` 1–2048, `MaxExecSec` 10–3600, `MaxInputVars` 1000–100000, `MaxChildren` 1–200; limit wysyłki zmienia też `client_max_body_size`. Pakiety na wersję: `fpm cli mbstring xml bcmath curl intl zip gd redis mysql`.
- [ ] **Step 2:** Test `vm` `TestPHPUpgradeRestartsSites`: po wymianie pakietu PHP procesy stron używają nowego pliku (`/proc/<pid>/exe` i `maps` bez `(deleted)`), a strona na innej wersji nie zostaje zrestartowana. Bez tego poprawka bezpieczeństwa byłaby zainstalowana, ale nieaktywna.
- [ ] **Step 3:** FAIL, implementacja (`DPkg::Post-Invoke` woła `simple-panel hook post-dpkg`; błąd haka nie psuje apt), PASS. Commit `feat(php): versions, limits, restart after upgrades`.

### Task 14: Certyfikaty

**Files:** Create `internal/agent/tls.go`, `internal/web/tls.go`, testy, `test/vm/tls_test.go`; Modify `internal/api/site.go`

**Interfaces:** Produces: `TLSSpec{Mode string}` z wartościami `selfsigned`, `letsencrypt`, `custom`; `OpTLSIssue`, `OpTLSUpload` = `"tls.issue"`, `"tls.upload"`.

- [ ] **Step 1:** Testy: przed zamówieniem panel porównuje rekordy A i AAAA wszystkich nazw z adresami serwera i przy niezgodności nie woła certbota, tylko podaje `example.com points to 203.0.113.5, this server is 198.51.100.7`; adresy Cloudflare dają ostrzeżenie zamiast odmowy; po 3 nieudanych próbach w godzinę następna wymaga odczekania; nieudane zamówienie zostawia działający poprzedni certyfikat; własny certyfikat jest odrzucany, gdy klucz nie pasuje, wygasł albo nie obejmuje domeny; klucz prywatny nie trafia do bazy, logu zadania ani dziennika.
- [ ] **Step 2:** Test `vm` z lokalnym serwerem ACME (Pebble): wydanie, dodanie aliasu, odnowienie z przeładowaniem nginx.
- [ ] **Step 3:** FAIL, implementacja (certbot, webroot `/var/lib/simple-panel/acme`), PASS. Ten sam mechanizm obsługuje certyfikat panelu. Commit `feat(tls): Let's Encrypt, custom and self-signed certificates`.

### Task 15: Bazy danych

**Files:** Create `internal/agent/db.go`, `internal/web/databases.go`, testy, `test/vm/db_test.go`

**Interfaces:** Produces: `OpDBCreate`, `OpDBDrop`, `OpDBResetPassword` = `"db.create"`, `"db.drop"`, `"db.reset_password"`; `DBCreate{Site ident.Domain; Name, User ident.DBName}` zwraca `DBSecret{Password string}`.

- [ ] **Step 1:** Testy: hasło ma 32 znaki `[A-Za-z0-9]` i generuje je agent; wynik z hasłem widać raz i nie ma go w bazie, logu zadania ani dzienniku; usunięcie wymaga TOTP.
- [ ] **Step 2:** Testy `vm`: użytkownik bazy A nie widzi bazy B; MariaDB słucha tylko na `127.0.0.1` i gnieździe; usunięcie strony usuwa jej bazy dopiero po wykonaniu ostatniej kopii (od zadania 19, wcześniej po potwierdzeniu).
- [ ] **Step 3:** FAIL, implementacja (`mariadb` przez gniazdo jako root, SQL na wejściu standardowym), PASS. Commit `feat(db): per-site MariaDB databases`.

### Task 16: Cron

**Files:** Create `internal/agent/cron.go`, `internal/web/cron.go`, `cmd/simple-panel/cronrun.go`, testy, `test/vm/cron_test.go`

**Interfaces:** Produces: `OpCronApply = "cron.apply"` z pełną listą zadań strony: `CronJob{ID int64; Schedule ident.CronExpr; Command string; Enabled bool}`.

- [ ] **Step 1:** Testy: `/etc/cron.d/sp-<user>` zawiera tylko harmonogram, użytkownika i `simple-panel cron-run <id>`, nigdy treści polecenia; polecenie z `%`, cudzysłowami i `$(...)` wykonuje się dosłownie jak w powłoce użytkownika; znak nowej linii w poleceniu jest odrzucany; nowe uruchomienie tego samego zadania nie startuje, gdy poprzednie trwa.
- [ ] **Step 2:** Test `vm`: zadanie działa z UID strony, ekran pokazuje czas, kod wyjścia i ostatnie 64 KiB wyjścia.
- [ ] **Step 3:** FAIL, implementacja, PASS. Commit `feat(cron): per-site scheduled jobs`.

### Task 17: Klucze SSH, SFTP i logi

**Files:** Create `internal/agent/{sshkeys,logs}.go`, `internal/web/{sshkeys,logs}.go`, `packaging/logrotate`, testy, `test/vm/ssh_test.go`

**Interfaces:** Produces: `OpSSHKeysApply = "sshkeys.apply"` (pełna lista kluczy strony), `OpLogsTail = "logs.tail"` z `LogQuery{Site ident.Domain; Kind string; Contains string; Lines int}`, gdzie `Kind` to `access`, `error`, `php` lub `cron`.

- [ ] **Step 1:** Testy: klucz z opcjami jest odrzucany; `Lines` najwyżej 2000; znaki sterujące w logu są kodowane przy wyświetlaniu.
- [ ] **Step 2:** Testy `vm`: SSH i SFTP działają z kluczem z panelu; dopisanie klucza do `~/.ssh/authorized_keys` przez skrypt na stronie nie daje dostępu; tunel do `127.0.0.1:3306` działa, a do innych adresów nie; rotacja logów nie gubi wpisów i nie wymaga restartu.
- [ ] **Step 3:** FAIL, implementacja (`Match Group sp-sites`, `AuthorizedKeysFile /etc/ssh/authorized_keys.d/%u`, `PasswordAuthentication no`, `PermitOpen 127.0.0.1:3306`; `sshd -t` przed przeładowaniem), PASS. Commit `feat(ssh): site keys, SFTP and log viewer`.

### Task 18: Dostęp do stron i firewall

**Files:** Create `internal/agent/{firewall,cloudflare}.go`, `internal/web/{access,firewall}.go`, testy, `test/vm/access_test.go`; Modify `internal/api/site.go`, `internal/agent/nginx.go`

**Interfaces:** Produces: `AccessSpec{Redirects []Redirect; HTTP3, CloudflareOnly bool; BasicAuth *BasicAuth; BlockedIPs []netip.Prefix}`; `Redirect{From string; To string; Code int}` z kodem 301 lub 302; `OpFirewallApply = "firewall.apply"` z `FirewallRule{Port ident.Port; Proto string; From *netip.Prefix; Note string}`.

- [ ] **Step 1:** Testy: `From` i `To` z `$`, `;`, `{`, białym znakiem lub nową linią są odrzucane; przekierowanie na siebie jest odrzucane; ścieżka `/.well-known/acme-challenge/` działa przy każdej kombinacji ustawień; reguły firewalla nie da się użyć do zamknięcia portów SSH, 80, 443 i 8443.
- [ ] **Step 2:** Testy `vm`: HTTP/3 odpowiada (`curl --http3-only` lub klient w Go); przy `CloudflareOnly` żądanie spoza zakresów Cloudflare jest zrywane, a prawdziwy adres klienta trafia do logu; blokada IP i hasło na stronę działają; reguła firewalla przeżywa restart.
- [ ] **Step 3:** FAIL, implementacja (lista Cloudflare wbudowana i odświeżana raz dziennie, a nowa lista jest przyjmowana tylko, gdy wszystkie wpisy to poprawne zakresy i jest ich co najmniej 10), PASS. Commit `feat(access): redirects, Cloudflare-only, site passwords, firewall`.

### Task 19: Kopie zapasowe

**Files:** Create `internal/agent/backup.go`, `internal/web/backups.go`, `cmd/simple-panel/backup.go`, `packaging/simple-panel-backup.{service,timer}`, testy, `test/vm/backup_test.go`

**Interfaces:** Produces: polecenia roota `backup setup`, `backup retention --days N`, `backup run`, `backup restore --site <domena> [--snapshot id] [--files] [--db]`; `OpBackupRun`, `OpBackupList`, `OpBackupRestore`, `OpBackupSchedule` = `"backup.run"`, `"backup.list"`, `"backup.restore"`, `"backup.schedule"`.

Decyzje: restic, repozytorium lokalne `/var/backups/simple-panel` i opcjonalne zdalne, jedno hasło pokazywane w terminalu jako klucz odzyskiwania. Domyślnie co 24 godziny i 14 dni przechowywania (`--keep-within`). Harmonogram z przeglądarki: co 1, 6, 12 lub 24 godziny, bez możliwości wyłączenia. W kopii są też baza i konfiguracja panelu.

- [ ] **Step 1:** Testy: na liście operacji agenta nie ma usuwania kopii ani zmiany czasu przechowywania; dane S3 i klucz nie występują w odpowiedziach agenta; `retention` poniżej 3 dni jest odrzucane; brak miejsca na dysku kończy kopię czytelnym błędem i nie usuwa starych.
- [ ] **Step 2:** Testy `vm` (zdalne repozytorium: lokalny serwer zgodny z S3 i drugi raz SFTP): przywrócenie samych plików, samej bazy i obu; dowiązanie w kopii wskazujące na `/etc` nie powoduje zapisu poza stroną; nieudane przywrócenie zostawia stronę sprzed próby; usunięcie strony robi najpierw kopię, a gdy ta się nie uda, przerywa usuwanie.
- [ ] **Step 3:** Test `vm` `TestDisasterRecovery`: na nowej maszynie, mając tylko dane S3 i klucz odzyskiwania, `backup setup` i `backup restore` odtwarzają stronę z bazą, a panel ją pokazuje.
- [ ] **Step 4:** FAIL, implementacja, PASS. Pliki przywraca `restic dump --archive tar` do procesu `fsop` z uprawnieniami strony, w nowym katalogu obok, który na końcu zastępuje stary przez `rename`. Baza trafia najpierw do bazy tymczasowej. Commit `feat(backup): restic backups and per-site restore`.

### Task 20: Serwer, aktualizacje i dziennik

**Files:** Create `internal/agent/server.go`, `internal/web/{server,audit}.go`, testy, `test/vm/server_test.go`

**Interfaces:** Produces: `OpServerStatus`, `OpServiceRestart`, `OpUpdatesList`, `OpUpdatesInstall`, `OpUpdatesMode` = `"server.status"`, `"service.restart"`, `"updates.list"`, `"updates.install"`, `"updates.mode"`. `UpdatesMode{Source string; Auto bool}`, gdzie `Source` to `sury`, `nginx`, `mariadb` lub `panel`.

- [ ] **Step 1:** Testy: restart możliwy tylko dla nginx, MariaDB, fail2ban, crona i PHP stron; tryb ręczny usuwa dane źródło z listy automatycznych aktualizacji i pokazuje stałe ostrzeżenie, a poprawek bezpieczeństwa Debiana nie da się wyłączyć; dziennik zapisuje kto, co, na czym, skąd i z jakim wynikiem, bez sekretów; panel nie ma funkcji edycji ani usuwania wpisów dziennika.
- [ ] **Step 2:** Testy `vm`: starsza wersja pakietu pojawia się jako oczekująca i `updates.install` ją aktualizuje bez zadawania pytań; plik `/var/run/reboot-required` daje komunikat; ręczna zmiana w pliku konfiguracji strony pokazuje się jako rozbieżność, a przycisk naprawy ją usuwa.
- [ ] **Step 3:** Pulpit ostrzega o: niepotwierdzonym SSH, nieudanej lub starszej niż 48 godzin kopii, braku kopii zdalnej, certyfikacie ważnym krócej niż 14 dni, dysku zajętym w 85%, stronie na PHP po `EOL()`.
- [ ] **Step 4:** FAIL, implementacja (sprawdzanie aktualizacji co 6 godzin), PASS. Commit `feat(server): status, updates, audit log`.

---

# Kamień 4: odbiór

### Task 21: Testy ataków i przegląd bezpieczeństwa

**Files:** Create `test/vm/attack_test.go`, `test/vm/acceptance_test.go`, `docs/security.md`

- [ ] **Step 1:** `attack_test.go` zakłada przejęty `serve`: test jako użytkownik `simple-panel` woła każdą operację agenta z zestawem złych wartości (`../`, nowa linia, `-o`, `$(id)`, dowiązania podstawione w katalogu strony, wyścig podmiany katalogu na dowiązanie). Warunek: sumy plików w `/etc`, `/root` i u drugiej strony bez zmian, brak nowych użytkowników i plików SUID. Lista operacji pochodzi z rejestru serwera, więc nowa operacja bez przypadków testowych powoduje błąd.
- [ ] **Step 2:** `acceptance_test.go`: osiem kryteriów ze specyfikacji, każde jako osobny test o nazwie `TestAcceptance1` … `TestAcceptance7`; kryterium 8 to wynik kroku 3.
- [ ] **Step 3:** Przegląd bezpieczeństwa całego kodu przez niezależnego recenzenta, według `~/AI/aiPanel/docs/threat-model.md` i znanych klas luk z CloudPanel i HestiaCP: dowiązania w katalogach użytkowników, konfiguracja interpretowana jako kod, zaufanie do nagłówków z adresem klienta, polecenia z podniesionymi prawami. Błędy krytyczne i wysokie naprawione, każdy z testem.
- [ ] **Step 4:** Pełny przebieg na amd64 (maszyna w chmurze lub CI z KVM), nie tylko na arm64.
- [ ] **Step 5:** Commit `test: attack suite and stage 1 acceptance`.

### Task 22: Dokumentacja i pilotaż

**Files:** Create `README.md`, `docs/{install,recovery,migrate-from-cloudpanel,php-fallback}.md`

- [ ] **Step 1:** `recovery.md`: utrata hasła bramki, telefonu z TOTP, klucza SSH i całego serwera. Każdą procedurę wykonaj na maszynie testowej dokładnie tak, jak jest opisana.
- [ ] **Step 2:** `migrate-from-cloudpanel.md`: ręczne przeniesienie jednej strony (pliki, baza, cron, DNS). `php-fallback.md`: przejście stron na PHP 8.4 z Debiana, wykonane próbnie.
- [ ] **Step 3:** Commit `docs: install, recovery and migration`.
- [ ] **Step 4:** Pilotaż na serwerze wskazanym przez właściciela. Domena repozytorium pakietów musi być do tego czasu wybrana. Instalacja na prawdziwym serwerze wymaga jego osobnej zgody.
