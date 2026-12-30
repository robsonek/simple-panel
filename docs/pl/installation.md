# Instalacja

Instalacja trwa kilka minut. Na jej końcu dostajesz adres panelu i link, pod którym utworzysz swoje konto. Instalator mówi po angielsku, ale wszystko, na co trzeba mu odpowiedzieć, i wszystko, co trzeba zapisać, jest opisane na tej stronie.

## Czego potrzebujesz

- **Czysty Debian 13,** na maszynie wirtualnej lub fizycznej, amd64 albo arm64, z co najmniej 2 GB pamięci. W kontenerze to nie działa, a instalator odmawia, jeśli na serwerze jest już zainstalowany serwer WWW, baza danych albo inny panel.
- **Dostęp przez SSH,** jako root albo jako użytkownik z `sudo`.
- **Twój publiczny klucz SSH.** To wiersz w pliku takim jak `~/.ssh/id_ed25519.pub` na Twoim komputerze. Jeśli go nie masz, utworzy go tam polecenie `ssh-keygen -t ed25519`.
- **Miejsce na witryny,** na dysku, na którym jest `/var/www`. Jeśli ma to być inny dysk, zamontuj go właśnie tam: panel nie przyjmuje dowiązania w miejscu `/var/www`. Jeśli montujesz tam tylko katalog z jakiegoś dysku, umieść ten katalog w takim, do którego wejdzie tylko root (`chmod 700`), bo przez jego drugą ścieżkę witryny mogłyby dostać się do siebie nawzajem.
- **Domena dla panelu,** jeśli ją masz. Jej DNS musi prowadzić do serwera. Jest tylko dla panelu i nigdy nie może być witryną, więc wybierz nazwę taką jak `panel.example.com`, a nie `example.com`. Bez domeny panel działa pod adresem IP serwera, z własnym certyfikatem, przed którym przeglądarki ostrzegają.

Jeśli Twój dostawca ma własną zaporę, otwórz w niej porty 22, 80 i 443 dla TCP, a jeśli chcesz mieć HTTP/3, to także 443 dla UDP.

## Instalowanie

Jeśli logujesz się jako root, wykonaj na serwerze:

```sh
apt update && apt install -y curl
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | bash
```

Jeśli masz innego użytkownika, który może używać `sudo`, wykonaj:

```sh
sudo apt update && sudo apt install -y curl
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

Pierwszy wiersz instaluje `curl`, którego nie ma w minimalnej instalacji Debiana. Jeśli serwer odpowiada, że nie znalazł `sudo` („sudo: command not found”), przełącz się na roota poleceniem `su -` i użyj poleceń dla roota.

Użytkownik, który uruchamia instalator, jest od tej pory administratorem serwera. Instalator nie tworzy żadnego innego i podaje jego nazwę, zanim o cokolwiek zapyta.

Instalator zadaje dwa pytania, a jeśli nie możesz się jeszcze zalogować kluczem, trzy. Odpowiedź wpisujesz po znaku `>` i zatwierdzasz klawiszem Enter. Jeśli odpowiedź jest niepoprawna, instalator podaje powód i czeka na następną.

- **„Domain of the panel, for example panel.example.com. No site can have this domain, so do not enter one that is to have a site, such as example.com. Leave it empty to use the address of the server.”:** pytanie o domenę panelu. Wpisz nazwę taką jak `panel.example.com`, ale nie domenę, pod którą ma działać witryna. Jeśli nie masz domeny dla panelu, naciśnij tylko Enter: panel będzie działać pod adresem IP serwera.
- **„E-mail address, for messages of Let's Encrypt about certificates.”:** wpisz swój adres e-mail. Jest dla Let's Encrypt, na maile o certyfikatach.
- **„Your public SSH key, the line in a file such as ~/.ssh/id_ed25519.pub on your computer.”:** wklej swój publiczny klucz SSH, cały wiersz z pliku na swoim komputerze. Musi to być plik z końcówką `.pub`: swojego prywatnego klucza SSH nie wklejaj nigdzie.

Potem instalator sam instaluje serwer WWW, PHP, bazę danych, zaporę i całą resztę.

**Jeśli instalacja się przerwie, wykonaj ostatnie polecenie jeszcze raz.** Instalator dokończy pracę i uzupełni to, czego brakuje.

Jeśli ten serwer się nie nadaje, instalator odmawia, podaje wszystkie powody i mówi, co z nimi zrobić. Na serwerze jest wtedy tylko pakiet panelu.

## Co zapisać na końcu

Na końcu instalator pokazuje te dane, tylko raz. Zanim zamkniesz okno, skopiuj wszystkie do swojego menedżera haseł:

- adres panelu („Address”), na przykład `https://panel.example.com/`;
- link do utworzenia Twojego konta w panelu („First account”). Działa raz, przez 30 minut. Jeśli to za krótko, `sudo simple-panel setup` pokaże nowy;
- polecenie, którym logujesz się przez SSH jako administrator serwera („Administrator”), i hasło awaryjne do konsoli Twojego dostawcy („Emergency password”). Tego hasła nie ma, jeśli ten użytkownik miał już swoje: wtedy tamto zostaje;
- klucz odzyskiwania kopii zapasowych („Recovery key”). Bez niego nikt nie odczyta kopii, nawet Ty. Trzymaj go w innym miejscu niż serwer, bo potrzebujesz go wtedy, gdy serwera już nie ma.

## Tworzenie konta

1. Otwórz link. Jeśli przeglądarka ostrzega przed certyfikatem, obejrzyj go w tym ostrzeżeniu i porównaj jego odcisk SHA-256 z tym, który pokazał instalator (pod „Certificate”). Przejdź dalej tylko wtedy, gdy są takie same.
2. Zeskanuj kod QR aplikacją uwierzytelniającą, wybierz login i hasło, które ma co najmniej 12 znaków, i wpisz kod, który pokazuje aplikacja.
3. Zapisz dziesięć kodów odzyskiwania, które są pokazywane tylko teraz. Wpuszczą Cię, jeśli stracisz aplikację.

Logowanie do panelu widzi każdy w internecie. Jeśli zawsze łączysz się z tych samych adresów, [wpuść tylko je](access.md#letting-only-some-addresses-in). Możesz też postawić przed nim [jeszcze jedno hasło](access.md#a-password-in-front-of-the-panel).

Jak logować się od tej pory, mówi strona [Logowanie i dostęp](access.md).

## Dwa kroki, które zabezpieczają serwer

1. Zaloguj się przez SSH swoim kluczem w nowym terminalu, poleceniem, które pokazał instalator, i wykonaj tam:

   ```sh
   sudo simple-panel ssh confirm
   ```

   Od tej pory SSH przyjmuje tylko klucze, a root nie może się logować, chyba że to on jest administratorem. Żeby nie odciąć Ci dostępu, polecenie odmawia, jeśli ta sesja nie została otwarta Twoim kluczem. Dopóki SSH przyjmuje hasła albo roota, ostrzega o tym każda strona panelu.

   Przez SSH wejdziesz wtedy tylko swoim kluczem. [Dodaj drugi](access.md#the-keys-of-the-administrator) już teraz, na przykład z innego komputera.

2. Dodaj miejsce na kopie zapasowe poza serwerem. Kopie na samym serwerze przepadają razem z nim. Potrzebujesz bucketa u dostawcy S3 albo konta na innym serwerze:

   ```sh
   sudo simple-panel backup setup
   ```

   Zobacz [Zdalne miejsce na S3](backups.md#a-remote-place-on-s3) albo [Zdalne miejsce przez SFTP](backups.md#a-remote-place-over-sftp).

Potem ustaw, żeby serwer [wysyłał Ci maila](notifications.md), gdy coś wymaga Twojej uwagi. Dowiesz się o tym wtedy bez zaglądania do panelu.

## Instalowanie ze skryptu

Opcje instalatora podaje się po `-s --`. Z opcją `--non-interactive` o nic nie pyta:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash -s -- --non-interactive --domain panel.example.com --email you@example.com --admin-key "ssh-ed25519 AAAA... you@laptop"
```

Jako root pomiń `sudo`. Pomiń `--domain`, jeśli panel nie ma domeny, a `--admin-key`, jeśli możesz się już zalogować kluczem.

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

Nie musisz wierzyć na słowo, że pakiet powstał z publicznego kodu. Od wersji 0.3.0 każdy pakiet buduje także GitHub i poświadcza, z jakiego kodu. Opiekun projektu buduje to samo na innym komputerze i podpisuje wersję tylko wtedy, gdy oba pakiety są identyczne co do bajta.

Potrzebujesz programu git, [programu GitHuba](https://cli.github.com) w wersji 2.102.0 lub nowszej i konta na GitHubie, najlepiej na własnym komputerze. Wykonaj to: zamiast `VERSION` wpisz wersję ze swojego serwera, którą pokazuje tam `simple-panel version`, i podaj jego architekturę. Na stronie są trzy ostatnie wersje:

```sh
version=VERSION arch=amd64 repo=robsonek/simple-panel
package=simple-panel_${version}_$arch.deb
curl -fsSLO "https://robsonek.github.io/simple-panel/pool/main/s/simple-panel/$package"
commit=$(git ls-remote "https://github.com/$repo" "refs/tags/v$version" "refs/tags/v$version^{}" | tail -n 1 | cut -f1)
gh attestation verify "$package" --repo "$repo" --limit 1000 --signer-workflow "$repo/.github/workflows/release.yml" --source-ref "refs/tags/v$version" --source-digest "${commit:?no such tag}" --signer-digest "$commit" --deny-self-hosted-runners && echo "Built from https://github.com/$repo/tree/$commit"
```

Lepszy niż plik ze strony jest ten, który dostaje Twój serwer: `apt-get download simple-panel=VERSION` zapisuje go w bieżącym katalogu, a apt sprawdza jego podpis. Skopiuj go na swój komputer i pomiń wiersz z `curl`.

- To dowodzi, że ten plik zbudował komputer GitHuba, według pliku `.github/workflows/release.yml` z pokazanego commita i z jego kodu. Jedno i drugie każdy może tam przeczytać.
- Nie dowodzi, że kod jest dobry ani że tag ustawił opiekun projektu, a nie ktoś, kto włamał się na jego konto. Od tego jest podpis, który sprawdza apt. Nie mówi to też nic o `install.sh`, a GitHubowi trzeba zaufać.

Nie pomijaj żadnej z opcji: bez nich liczy się też wszystko, co dał poświadczyć ktokolwiek z dostępem do repozytorium.

Możesz też zbudować pakiet samodzielnie i obyć się bez tego zaufania. Z programami Go, git, make i bash na Linuksie albo macOS powstają te same pliki. Ostatni wiersz porównuje jeden z nich z pakietem pobranym wyżej i nic nie mówi, jeśli są identyczne:

```sh
git clone --branch "v$version" https://github.com/robsonek/simple-panel
cd simple-panel
scripts/build-packages.sh "v$version"
cmp "dist/$package" "../$package"
```

## Ponowne uruchomienie instalatora

`sudo simple-panel setup` możesz wykonać w każdej chwili. Instalator sprawdza cały serwer, naprawia to, co jest zepsute, a to, co zostało zmienione celowo, zostawia i wymienia na końcu. Spróbuj tego najpierw, jeśli coś na serwerze jest uszkodzone.
