# Instalacja

Instalacja trwa kilka minut. Na jej końcu dostajesz adres panelu i link, pod którym utworzysz swoje konto. Instalator mówi po angielsku, a ta strona opisuje wszystko, na co trzeba mu odpowiedzieć.

## Czego potrzebujesz

- **Świeży Debian 13,** na maszynie wirtualnej lub fizycznej, amd64 albo arm64, z co najmniej 2 GB pamięci. W kontenerze to nie działa. Nasze polecenie jest pierwszym, które tam wykonujesz: instalator nadpisuje ustawienia, które zastanie.
- **Twój publiczny klucz SSH,** jeśli na razie logujesz się hasłem. To wiersz w pliku takim jak `~/.ssh/id_ed25519.pub` na Twoim komputerze, a tworzy go tam `ssh-keygen -t ed25519`.
- **Domena dla panelu,** jeśli ją masz. Jej DNS musi prowadzić do serwera. Żadna witryna nie może jej mieć, więc wybierz `panel.example.com`, a nie `example.com`. Bez niej panel działa pod adresem IP, a przeglądarki ostrzegają przed jego certyfikatem.

Jeśli Twój dostawca ma własną zaporę, otwórz w niej porty 22, 80 i 443 dla TCP oraz 443 dla UDP. Jeśli witryny mają być na innym dysku, zamontuj go w `/var/www`.

## Instalowanie

Jako root:

```sh
apt update && apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | bash
```

Jako inny użytkownik, który może używać `sudo`:

```sh
sudo apt update && sudo apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

Instalator pyta, czy to świeży Debian 13 („Is this a fresh Debian 13?”). Wpisz `y`. Potem pyta o domenę („Domain of the panel”), którą możesz zostawić pustą, a jeśli na serwerze nie ma jeszcze Twojego klucza, także o publiczny klucz SSH („Your public SSH key”). Kto uruchamia instalator, jest od tej pory administratorem serwera.

Serwera baz danych jeszcze przy tym nie ma. MariaDB albo PostgreSQL pojawia się razem z pierwszą [bazą danych](databases.md), która go potrzebuje, a panel najpierw o to pyta.

**Jeśli instalacja się przerwie, wykonaj to samo polecenie jeszcze raz.** Instalator ruszy dalej od miejsca, w którym skończył. Jeśli serwer wyłączył się w trakcie instalowania pakietów, apt zatrzyma się i poda polecenie, które je naprawia: wykonaj najpierw `sudo dpkg --configure -a`.

## Co zapisać na końcu

Na końcu instalator pokazuje te dane, tylko raz. Zanim zamkniesz okno, skopiuj je do swojego menedżera haseł:

- adres panelu („Address”) i link do utworzenia konta („First account”), który działa raz, przez 30 minut. Nowy pokaże `sudo simple-panel setup`;
- polecenie, którym logujesz się przez SSH („Administrator”), i hasło awaryjne do konsoli dostawcy („Emergency password”), jeśli wcześniej nie było żadnego hasła;
- klucz odzyskiwania kopii zapasowych („Recovery key”). Bez niego nikt nie odczyta kopii. Trzymaj go w innym miejscu niż serwer.

## Tworzenie konta

1. Otwórz link. Jeśli przeglądarka ostrzega przed certyfikatem, porównaj jego odcisk SHA-256 z tym, który pokazał instalator („Certificate”), i przejdź dalej tylko wtedy, gdy są takie same.
2. Zeskanuj kod QR aplikacją uwierzytelniającą, wybierz login i hasło, które ma co najmniej 12 znaków, i wpisz kod, który pokazuje aplikacja.
3. Zapisz dziesięć kodów odzyskiwania, które są pokazywane tylko teraz.

Jeśli zawsze łączysz się z tych samych adresów, [wpuść do panelu tylko je](access.md#letting-only-some-addresses-in).

## Dwa kroki, które zabezpieczają serwer

1. Zaloguj się przez SSH swoim kluczem w nowym terminalu i wyłącz tam hasła:

   ```sh
   sudo simple-panel ssh confirm
   ```

   Polecenie odmawia, jeśli ta sesja nie została otwarta Twoim kluczem, więc nie odetniesz sobie dostępu. [Dodaj drugi klucz](access.md#the-keys-of-the-administrator) już teraz, na przykład z innego komputera.

2. Dodaj miejsce na kopie zapasowe poza serwerem, [na S3](backups.md#a-remote-place-on-s3) albo [przez SFTP](backups.md#a-remote-place-over-sftp). Kopie na samym serwerze przepadają razem z nim.

   ```sh
   sudo simple-panel backup setup
   ```

Potem ustaw, żeby serwer [wysyłał Ci maila](notifications.md), gdy coś wymaga Twojej uwagi.

## Instalowanie ze skryptu

Z opcją `--non-interactive` instalator o nic nie pyta:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash -s -- --non-interactive --domain panel.example.com --admin-key "ssh-ed25519 AAAA... you@laptop"
```

Pomiń `--domain`, jeśli panel nie ma domeny, a `--admin-key`, jeśli możesz się już zalogować kluczem.

## Sprawdzanie, co instalujesz

Instalator dodaje do serwera repozytorium pakietów panelu, a apt sprawdza jego podpis. Oto odcisk klucza:

```text
C9A0 4145 FE9E C04E 9A11  335A 3AFD 3454 5C1D 9B93
```

To polecenie pokazuje odcisk klucza, który ma Twój serwer:

```sh
gpg --show-keys --with-fingerprint /usr/share/keyrings/simple-panel-archive-keyring.asc
```

### Skąd pochodzi pakiet

Każdy pakiet buduje także GitHub i poświadcza, z jakiego kodu. Opiekun projektu buduje to samo na innym komputerze i podpisuje wersję tylko wtedy, gdy oba pakiety są identyczne co do bajta.

Potrzebujesz programu git, [programu GitHuba](https://cli.github.com) w wersji 2.102.0 lub nowszej i konta na GitHubie, najlepiej na własnym komputerze. Wykonaj to: zamiast `VERSION` wpisz wersję ze swojego serwera, którą pokazuje tam `simple-panel version`, i podaj jego architekturę. Na stronie są trzy ostatnie wersje:

```sh
version=VERSION arch=amd64 repo=robsonek/simple-panel
package=simple-panel_${version}_$arch.deb
curl -fsSLO "https://robsonek.github.io/simple-panel/pool/main/s/simple-panel/$package"
commit=$(git ls-remote "https://github.com/$repo" "refs/tags/v$version" "refs/tags/v$version^{}" | tail -n 1 | cut -f1)
gh attestation verify "$package" --repo "$repo" --limit 1000 --signer-workflow "$repo/.github/workflows/release.yml" --source-ref "refs/tags/v$version" --source-digest "${commit:?no such tag}" --signer-digest "$commit" --deny-self-hosted-runners && echo "Built from https://github.com/$repo/tree/$commit"
```

Lepszy niż plik ze strony jest ten, który dostaje Twój serwer: `apt-get download simple-panel=VERSION` zapisuje go w bieżącym katalogu, a apt sprawdza jego podpis. Skopiuj go na swój komputer i pomiń wiersz z `curl`.

To dowodzi, że ten plik zbudował komputer GitHuba z pokazanego commita. Nie dowodzi, że kod jest dobry, ani kto ustawił tag: od tego jest podpis, który sprawdza apt. Nie mówi też nic o `install.sh`. Nie pomijaj żadnej z opcji, bo bez nich polecenie uzna też każdy plik, dla którego poświadczenie uzyskał ktokolwiek z dostępem do repozytorium.

Możesz też samodzielnie zbudować te same pliki programami Go, git, make i bash na Linuksie albo macOS. Ostatni wiersz nic nie mówi, jeśli pakiet jest taki sam:

```sh
git clone --branch "v$version" https://github.com/robsonek/simple-panel
cd simple-panel
scripts/build-packages.sh "v$version"
cmp "dist/$package" "../$package"
```

## Ponowne uruchomienie instalatora

`sudo simple-panel setup` możesz wykonać w każdej chwili. Naprawia to, co jest zepsute, i przywraca pliki i usługi panelu, także usługę, którą ktoś wyłączył. To, co wybierzesz w panelu, zostaje. Instalator nie włącza też z powrotem [kopii zapasowych, które wyłączysz](backups.md#if-you-want-no-backups), i nie wyłącza haseł do SSH, na które znowu pozwolisz: te hasła zgłasza na końcu jako błąd. Nie każe też serwerowi SSH wczytać plików, które zmienił ktoś inny, i o nich też mówi. Spróbuj tego najpierw, jeśli coś na serwerze jest uszkodzone.
