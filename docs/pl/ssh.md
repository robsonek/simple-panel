# SSH i SFTP

Przez SSH wykonujesz polecenia w witrynie, a przez SFTP kopiujesz jej pliki. Jedno i drugie wymaga klucza, a nigdy hasła.

## Dawanie komuś dostępu

1. Jeśli ta osoba nie ma jeszcze klucza, to polecenie tworzy parę kluczy na jej komputerze:

   ```sh
   ssh-keygen -t ed25519
   ```

2. Otwórz witrynę i przejdź do zakładki **SSH**. Rozwiń **Dodaj klucz**, jeśli jest zwinięte, i wklej zawartość pliku `~/.ssh/id_ed25519.pub`, czyli jeden wiersz. Plik bez `.pub` to klucz prywatny i nigdy nie opuszcza komputera.
3. Wpisz nazwę, aby później wiedzieć, czyj to klucz. Wybierz **Dalej** i potwierdź kodem.

W pytaniu przed podaniem kodu apostrof i niektóre inne znaki nazwy są pokazane jako kropka, na przykład „Anna·s laptop”, żeby żadna nazwa nie mogła wyglądać jak słowa panelu. Sama nazwa zostaje taka, jaką wpisujesz.

Kto ma ten klucz, może zmieniać wszystkie pliki tej witryny, czytać zapisane w nich hasła i uruchamiać programy.

## Łączenie się

Zakładka **SSH** ma gotowe polecenia w części **Połączenie**. Wyglądają tak:

```sh
ssh sp_example_com_0123ab@example.com
sftp sp_example_com_0123ab@example.com
```

Jesteś wtedy w katalogu witryny. `scp`, `rsync` i `git` używają tego samego adresu.

W programie z oknami, takim jak FileZilla albo WinSCP, wybierz protokół SFTP, a nie FTP. Wpisz serwer i nazwę użytkownika z zakładki, a zamiast hasła wybierz swój klucz prywatny.

## Co można zrobić w sesji

- `php` to wersja PHP tej witryny. Są też `git`, `curl` i `rsync`, ale domyślnie nie ma Node.js.
- `simple-panel site reload` przeładowuje PHP witryny i uruchamia ponownie jej [programy](programs.md). To ostatni krok [wdrożenia](deployment.md#why-the-reload-comes-last).
- `simple-panel program list` pokazuje programy witryny. Z `stop`, `start` albo `restart` i nazwą wstrzymasz program, uruchomisz go znów albo uruchomisz ponownie, zobacz [Wstrzymywanie programu z witryny](programs.md#pausing-a-program-from-the-site).
- `simple-panel help` wymienia wszystko, co `simple-panel` może zrobić dla witryny. Pozostałe jego polecenia są dla administratora.
- Sesja widzi pliki swojej witryny i żadnej innej, a procesów spoza sesji nie widzi wcale.
- Programy, które uruchomisz, kończą się razem z połączeniem, także te w tle. To, co ma uruchamiać się samo, dodaj na zakładce **Cron**, a to, co ma działać cały czas, na zakładce **Programy**.
- Sesja ma dostęp do tego samego co witryna, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). `git`, `curl` i `ssh` łączą się z internetem. W nowej witrynie dostają „Connection refused” albo „Could not connect to server”, gdy łączą się z samym tym serwerem albo z siecią prywatną, na przykład z tamtejszym serwerem git, dopóki nie zezwolisz na to na zakładce **Sieć**.
- Sesja nie może wybrać portu, na którym chce nasłuchiwać. Jedyne tunele to te do jej baz danych: pod `127.0.0.1`, na porcie 3306 dla MariaDB i 5432 dla PostgreSQL, zobacz [Program do baz danych na Twoim komputerze](databases.md#using-a-database-program-on-your-computer).

## Odbieranie dostępu

Wybierz **Usuń** obok klucza. Kończą się wtedy wszystkie otwarte sesje tej witryny, bez względu na to, kto je otworzył.

Wyłączona witryna nadal wpuszcza swoje klucze. Usuń je, jeśli tego nie chcesz.

Klucze z napisem **Tylko na serwerze** też pozwalają się zalogować, ale panel ich nie zna. Zdarza się to, gdy panel zainstalowano od nowa, gdy jakieś usuwanie nie dobiegło końca albo gdy ktoś dodał klucz na serwerze. Panel ich nie rusza, dopóki nie usuniesz ich tutaj. Usuń te, których nikt nie potrzebuje.

Klucz z napisem **Nie ma na serwerze** nikogo teraz nie wpuszcza, na przykład dlatego, że ktoś go tam usunął. Sesje, które nim otwarto, trwają dalej, a następna zmiana kluczy go przywraca: mówi o tym pytanie przed nią. Jeśli nikt nie ma się nim logować, usuń go także tutaj, a to zakończy te sesje.

## Dwa rodzaje logowania

- **Witryna:** jej nazwa użytkownika zaczyna się od `sp_`. Jej klucze są na zakładce **SSH** witryny. Nie może używać `sudo`.
- **Administrator serwera:** użytkownik, który uruchomił instalator. Wszystkie polecenia z `sudo simple-panel` wymagają tego użytkownika. Panel nie zarządza jego kluczami, zobacz [Klucze administratora](access.md#the-keys-of-the-administrator).

Pliki do witryny kopiuj jako użytkownik tej witryny. Jeśli skopiuje je administrator, należą do niewłaściwego użytkownika i witryna nie może ich zmieniać.

## Inny port dla SSH

1. Zapisz port we własnym pliku na serwerze:

   ```sh
   echo 'Port 2222' | sudo tee /etc/ssh/sshd_config.d/10-port.conf
   ```

2. Uruchom `sudo simple-panel setup`, zanim SSH odczyta ten plik. Polecenie otworzy nowy port w zaporze, dla tych samych osób co dotychczasowy. Na końcu zgłosi błąd, bo SSH jeszcze nie używa tego portu.
3. Uruchom `sudo sshd -t && sudo systemctl reload ssh`. Nie zamykaj swojej sesji i zaloguj się w drugiej: `ssh -p 2222` i adres jak dotąd.
4. Uruchom `sudo simple-panel setup` jeszcze raz. Zamknie to poprzedni port.

Jeśli najpierw przeładujesz SSH, zapora nie wpuści Cię na nowym porcie. Otwarta sesja działa dalej: uruchom w niej instalator.

Jeśli SSH nadal używa też poprzedniego portu, wiersz `Port` jest jeszcze w innym pliku. Znajdzie go `sudo grep -ri '^port' /etc/ssh`.

## Gdy nie możesz się połączyć

- **„Permission denied (publickey)”:** klucza nie ma na zakładce albo Twój program używa innego. Wskaże go `ssh -i ~/.ssh/id_ed25519`, a po nim adres. Sprawdź też nazwę użytkownika.
- **„Connection refused” albo brak odpowiedzi:** po pięciu nieudanych logowaniach w ciągu dziesięciu minut SSH przez godzinę nie wpuszcza nikogo z Twojego adresu. [Utracony dostęp](access.md#lost-access) mówi, jak zakończyć to od razu.
- **Zakładka pokazuje ostrzeżenie:** mówi ono, co jest nie tak. **Zastosuj ponownie klucze SSH** naprawia to, co zmieniono na serwerze, a najpierw mówi, co zrobi. Wymaga kodu, jeśli wpuszcza klucz, którego serwer teraz nie ma.
- **Od aktualizacji panelu nikt nie może wejść do żadnej witryny:** zobacz niżej.

### Nikt nie może wejść do żadnej witryny

Komunikat „The SSH server may not have read its configuration for sites” na zakładce **SSH** znaczy, że panel nie ma pewności, czy serwer SSH oddziela witryny od siebie. Dopóki jej nie ma, nikogo nie wpuszcza do żadnej witryny, a otwarte sesje witryn się kończą. Same witryny działają dalej, tak samo jak Twój własny dostęp jako administratora. Przez cały ten czas pulpit pokazuje „Nikt nie może zalogować się przez SSH do witryny” i jej nazwę.

Panel sam każe serwerowi SSH jeszcze raz wczytać pliki, ale nie wtedy, gdy mogłoby to wpuścić więcej osób, odciąć Ci dostęp albo gdy konfiguracja serwera SSH nie działa. Zakładka mówi wtedy, co stoi na przeszkodzie:

- **Plik serwera SSH został zmieniony, a serwer jeszcze go nie wczytał.** Najczęściej chodzi właśnie o to. Przed aktualizacją pulpit mówi, w starej wersji po angielsku, „Somebody has changed the files of the SSH server, and it has not read them since”: jeśli załatwisz to najpierw, witryny pozostaną otwarte.
- **Jego konfiguracja nie działa.** `sudo sshd -t` podaje wiersz z błędem. Popraw go.
- **Nasłuchuje na innym porcie, niż mówi jego konfiguracja.** Nie przeładowuj SSH przed pierwszym krokiem poniżej: zapora może Cię jeszcze nie wpuścić na nowym porcie.
- **Ma wiersz `Include`, którego nie ma w Debianie, albo dowiązanie w miejscu pliku lub katalogu.** Przenieś zawartość do plików w `/etc/ssh/sshd_config.d` i usuń ten wiersz albo umieść tam prawdziwy plik lub katalog. Same dwa kroki poniżej często wtedy nie wystarczą.
- **Na serwerze jest Twój własny użytkownik, którego nazwa zaczyna się od `sp_`,** tak jak nazwy użytkowników witryn. Zmień mu nazwę, gdy będzie to możliwe. Dwa kroki poniżej otwierają witryny znów także bez tego.

Potem każ serwerowi wczytać pliki:

1. Uruchom `sudo simple-panel setup`. Polecenie mówi, czy po tym, co ktoś zmienił, nadal się zalogujesz i czy SSH będzie wtedy przyjmować hasła albo użytkownika root.
2. Jeśli nie ma nic przeciwko, a Ty chcesz tego, o czym mówi, uruchom `sudo sshd -t && sudo systemctl reload ssh`. Nie zamykaj swojej sesji, dopóki nie zalogujesz się w drugiej.

W ciągu pięciu minut witryny są znów otwarte.
