# Bazy danych

Bazy danych to MariaDB. Każda należy do witryny i ma własnego użytkownika. Kopie zapasowe, przywracanie i usuwanie obejmują ją razem z witryną.

## Tworzenie bazy danych

1. Otwórz witrynę i przejdź do zakładki **Bazy danych**.
2. Rozwiń **Dodaj bazę danych**, jeśli jest zwinięte, wpisz nazwę i użytkownika i wybierz **Utwórz**. Dozwolone są małe litery, cyfry i `_`, a na początku musi być litera.
3. Od razu skopiuj hasło. Panel go nie przechowuje i pokazuje je tylko na tej stronie.

Twoja aplikacja potrzebuje tych danych:

| Ustawienie | Wartość |
|---|---|
| Host | `localhost` |
| Port | `3306` |
| Gniazdo (socket), tylko jeśli aplikacja o nie pyta | `/run/mysqld/mysqld.sock` |
| Baza danych, użytkownik i hasło | takie, jak pokazała strona |

Zakładka **Bazy danych** pokazuje host, port i gniazdo pod listą. Nazwa i użytkownik są w wierszu bazy danych.

Użytkownik może w tej bazie wszystko, a poza nią nic. Witryna może mieć 20 baz danych.

## Utracone hasło

Wybierz **Nowe hasło** obok bazy danych. Programy ze starym hasłem od razu tracą połączenie, więc zaraz potem wpisz nowe w ich konfiguracji.

## Kopiowanie danych

Zaloguj się poleceniem z zakładki **SSH** tej witryny. W poleceniach poniżej wpisz użytkownika bazy danych zamiast `USER`, a jej nazwę zamiast `DATABASE`. To polecenie zapisuje bazę danych do pliku:

```sh
mariadb-dump --single-transaction --routines --events -u USER -p DATABASE > dump.sql
```

A to wczytuje taki plik, na przykład z witryny, którą tu przenosisz:

```sh
mariadb -u USER -p DATABASE < dump.sql
```

Oba polecenia pytają o hasło bazy danych. Plik skopiuj przez SFTP, a potem go usuń. Nigdy nie umieszczaj go w katalogu publicznym.

## Program do baz danych na Twoim komputerze

Program na Twoim komputerze łączy się z MariaDB przez SSH, z dowolnego adresu i z Twoim kluczem. To najbezpieczniejszy sposób, więc [bezpośredni dostęp](#direct-access) wybierz tylko dla programu, który tego nie potrafi.

1. Dodaj swój klucz na zakładce **SSH** tej witryny, jeśli jeszcze go tam nie ma.
2. Na zakładce **Bazy danych** rozwiń **Program do baz danych** w części **Przez SSH**. Są tam wartości, o które pytają programy takie jak TablePlus, DBeaver, HeidiSQL i MySQL Workbench, a przy każdej przycisk, który ją kopiuje.
3. Wartości pod „SSH” wpisz tam, gdzie program pyta o połączenie SSH, i wskaż tam swój klucz prywatny, czyli plik bez `.pub`. W TablePlus wybierz „Over SSH” i zaznacz „Use SSH key”. W DBeaver wybierz znak plusa, a potem „SSH”. W HeidiSQL otwórz zakładkę „SSH tunnel” i zaznacz „Use SSH tunnel”. W MySQL Workbench wybierz metodę połączenia „Standard TCP/IP over SSH”. Nie ma tam pola na port SSH: jeśli nie jest to 22, dopisz go po serwerze, na przykład `panel.example.com:2222`.
4. Wartości pod „Baza danych” wpisz w zwykłych polach połączenia, razem z hasłem użytkownika bazy danych. Serwerem jest tam `127.0.0.1`: `localhost` zostanie odrzucony.

Jeśli Twój program nie ma pól dla SSH, rozwiń **Inny program**, skopiuj polecenie, wykonaj je na swoim komputerze i nie przerywaj go. Potem połącz program z `127.0.0.1`, port `3307`, używając użytkownika i hasła bazy danych.

## Bezpośredni dostęp

Inny serwer albo program, który nie potrafi łączyć się przez SSH, może połączyć się z bazą danych bez niego, z podanych adresów:

1. Na zakładce **Bazy danych** wybierz **Włącz** obok bazy danych w części **Bezpośredni dostęp**.
2. Wpisz adresy. Ten, z którego teraz korzystasz, już tam jest. Adres domowego łącza często się zmienia: wtedy łącz się przez SSH.
3. Wybierz, co wolno. **Tylko czytać** wystarczy do raportów i do przeglądania.
4. Wybierz **Dalej**. Następna strona mówi, co się stanie, i prosi o kod. Jeśli żadna baza danych nie miała dotąd bezpośredniego dostępu, MariaDB zostanie uruchomiona ponownie i przez kilka sekund żadna witryna na serwerze nie połączy się ze swoją bazą.
5. Od razu skopiuj hasło. Jest pokazywane tylko raz, przy pierwszym włączeniu, i nie zmienia się, gdy wyłączysz dostęp i włączysz go ponownie. Jeśli hasło może znać ktoś inny, wybierz **Nowe hasło**, zanim włączysz dostęp ponownie: działa to także wtedy, gdy jest wyłączony. Użytkownik to nazwa bazy danych z dopiskiem `-remote`. Użytkownik i hasło aplikacji się nie zmieniają.
6. Wpisz wartości w programie: są pod przyciskiem **Zmień** w wierszu bazy danych, a przy każdej jest przycisk, który ją kopiuje. Włącz w programie SSL, bo bez tego MariaDB odrzuca każdego. W DBeaver i HeidiSQL jest na początku wyłączone: oba mają w ustawieniach połączenia zakładkę „SSL”.

Co warto wiedzieć:

- **Potrzebna jest zapora.** Tylko ona chroni przed połączeniami z innych adresów. Dopóki jest wyłączona albo wpuszcza wszystkich, bezpośredni dostęp jest zamknięty. Gdy to naprawisz, otworzy się sam w ciągu minuty. Tak samo jest, gdy panel nie może sprawdzić zapory: w wierszu jest wtedy **Zamknięty** wraz z powodem. Jeśli jest tam **Nie wiadomo**, reguła, którą ktoś dodał przez `ufw`, może wpuszczać na port 3306 także innych: jest na stronie **Zapora** w części **Inne reguły**.
- **Program może sprawdzać serwer.** Samo SSL chroni przed podsłuchem, ale nie zauważy, jeśli ktoś podszyje się pod Twój serwer. Zobacz [Sprawdzanie certyfikatu](#checking-the-certificate).
- **Adresy są wspólne dla wszystkich baz danych.** Każda może mieć najwyżej 32 adresy i sieci, a wszystkie razem 100. Zapora wie tylko, kto może połączyć się z MariaDB, a nie z którą bazą. Kto może korzystać z jednej bazy, wejdzie więc też do każdej innej z bezpośrednim dostępem, do której zna hasło. Z MariaDB łączy się też każda witryna na tym serwerze. Usunięcie adresu z listy nie wystarczy więc, jeśli ktoś ma stracić dostęp na dobre: wybierz potem **Nowe hasło**.
- **Działa także wtedy, gdy witryna jest wyłączona.** Aby zamknąć też ten dostęp, wybierz **Wyłącz** obok bazy danych.
- **Dowiesz się, gdy nie działa.** Jeśli przez dłużej niż minutę lub dwie nikt nie może się połączyć, choć dostęp jest włączony, albo ktoś może nadal go mieć, choć jest wyłączony, zobaczysz to na stronie **Pulpit** i dostaniesz [maila](notifications.md).
- **Witryna może zobaczyć, kto się łączy.** Wyzwalacz w bazie danych może zapisać, z jakiego adresu ktoś coś zmienił. Może to zrobić także ten, kto włamie się do witryny.
- **To, co powstało przez ten dostęp, potrzebuje jego praw.** Dotyczy to widoków, wyzwalaczy, procedur i zdarzeń. Dopóki istnieją, nie można zmienić dostępu na **Tylko czytać**: operacja podaje ich nazwy. Najpierw utwórz je ponownie jako użytkownik aplikacji.

Aby zmienić adresy, wybierz **Zmień** obok bazy danych. Są tam też **Nowe hasło** i **Wyłącz**. Jeśli ktoś coś przez to traci, jego połączenia zostają przerwane. Razem z nimi mogą się przerwać połączenia innych, także z innymi bazami danych, ale oni od razu połączą się ponownie. Połączony może zostać tylko adres, który jest jeszcze na liście innej bazy danych: takie połączenie też przerywa **Nowe hasło**.

### Sprawdzanie certyfikatu

Panel tworzy dla MariaDB certyfikat, który nie zmienia się przez dziesięć lat. Program, który go zna, łączy się tylko z Twoim serwerem:

1. Pod przyciskiem **Zmień** w wierszu bazy danych wybierz **Pobierz** obok **Certyfikat CA**. W tym pliku nie ma nic tajnego.
2. Wskaż ten plik w programie i włącz w nim sprawdzanie. Wskaż go tylko w programie: Twój komputer nie musi mu ufać.

| Program | Gdzie wskazać plik | Co wybrać |
|---|---|---|
| TablePlus | „CA Cert” obok „SSL keys” | tryb SSL „VERIFY-SERVER-CERT” albo „VERIFY-CA”, gdy połączenie jest typu MySQL |
| DBeaver | „CA certificate” na zakładce „SSL” | „Verify server certificate” |
| HeidiSQL | „SSL CA certificate” na zakładce „SSL” | sprawdzanie CA |
| MySQL Workbench | „SSL CA File” na zakładce „SSL” | „Require and Verify CA” w polu „Use SSL” |
| `mariadb` w wierszu poleceń | `--ssl-ca=simple-panel-ca.pem` | `--ssl-verify-server-cert` |

Jeśli program porównuje też nazwę, łącz się z domeną panelu. Gdy panel nie ma domeny, w certyfikacie są adresy, które serwer ma w chwili jego utworzenia. Nie ma w nim adresu dodanego później ani takiego, który zna tylko Twój dostawca: przy takim adresie wybierz sprawdzanie bez nazwy.

Panel tworzy nowy certyfikat na miesiąc przed końcem ważności starego, gdy panel dostaje inną domenę, gdy bez domeny zmienia się główny adres serwera albo gdy serwer został zainstalowany od nowa. Pobierz go wtedy ponownie. Jeśli obok **Certyfikat CA** jest napisane, że będzie dostępny po następnym uruchomieniu MariaDB, to MariaDB używa jeszcze własnego certyfikatu, który zmienia się przy każdym uruchomieniu: tak jest, gdy bezpośredni dostęp był włączony, zanim panel miał wersję 0.8.1. MariaDB możesz uruchomić ponownie na stronie **Serwer**, gdy będzie Ci to pasować.

Klient `mariadb` od wersji 11.4 sprawdza serwer za pomocą hasła także bez tego pliku.

## Inne bazy danych

Panel zarządza tylko MariaDB. Aplikacja może jednak używać innej bazy danych, na przykład PostgreSQL, który instalujesz na tym serwerze, albo bazy na osobnym serwerze. Nowa witryna na początku nie może się z nią połączyć i dostaje „Connection refused”, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). Przy PostgreSQL pojawia się wtedy pytanie „Is the server running on that host and accepting TCP/IP connections?”, chociaż serwer bazy działa. Zezwól na to połączenie na zakładce **Sieć** tej witryny:

- **Na tym serwerze:** port tej bazy, na przykład 5432.
- **W kontenerze na tym serwerze:** port, który publikuje kontener, a w aplikacji `127.0.0.1` jako host. Publiczny adres serwera do tego nie działa.
- **Na innym serwerze w sieci prywatnej:** jego adres i port. Adresy Tailscale, z `100.64.0.0/10`, też liczą się jako sieć prywatna.

Baza danych w internecie niczego nie wymaga.

Jeśli włączysz silnik MariaDB, który łączy się z innymi serwerami, taki jak FEDERATED, CONNECT albo SPIDER, każda witryna z bazą danych może przez niego połączyć się ze wszystkim, z czym łączy się MariaDB. Te silniki są wyłączone, dopóki ich nie włączysz.

## Usuwanie bazy danych

Rozwiń **Usuń bazę danych** pod listą, wybierz bazę, wpisz jej nazwę i wybierz **Dalej**. Następna strona mówi, co przepadnie, i prosi o kod. To usuwa bazę danych ze wszystkimi danymi i jej użytkownika. Wszystko, co nadal jej używa, pokazuje od tej pory błędy, więc najpierw usuń ją z konfiguracji aplikacji. To, co było w niej przy ostatniej kopii zapasowej witryny, można [przywrócić](backups.md#restoring-a-site), dopóki ta kopia jest przechowywana.

## Gdy baza danych nie działa

- **„Access denied”:** użytkownik, hasło albo nazwa w konfiguracji aplikacji są błędne.
- **„Can't connect” z innego adresu:** adresu nie ma na liście w części **Bezpośredni dostęp** albo się zmienił. Jeśli coś jest nie tak na serwerze, mówi o tym wiersz tej bazy danych, także gdy zapora nie ma reguł dla IPv6: wpisz wtedy adres IPv4.
- **„Access denied” z innego adresu:** w programie wyłączone jest SSL albo użytkownik lub hasło są błędne. Nazwa użytkownika kończy się na `-remote`. Jeśli komunikat mówi, że konto jest zablokowane, wyłączony jest bezpośredni dostęp albo zapora.
- **„Too many connections”:** zakładka mówi, ile połączeń może mieć naraz każdy użytkownik. Bazy danych witryny dzielą się tym, co może mieć jedna witryna, więc przy wielu bazach jest to mniej, a bezpośredni dostęp liczy się jako jeszcze jedna. PHP potrzebuje zwykle po jednym połączeniu na każde jednoczesne żądanie.
- **MariaDB nie odpowiada:** strona **Serwer** mówi, czy MariaDB działa, i pozwala ją uruchomić. Jeśli działa, może być tylko zajęta: załaduj zakładkę ponownie po minucie.
- **Baza danych jest oznaczona „Niekompletna”:** jej tworzenie zostało przerwane albo panel nie mógł zapisać, że się skończyło. **Nowe hasło** je dokończy.
- **Baza danych jest oznaczona „Nieusunięta”:** jej ostatnie usuwanie się nie udało albo zostało przerwane. Jej użytkownika może już nie być, a wtedy programy dostają „Access denied”. Usuń ją ponownie albo ją zachowaj: **Nowe hasło** przywraca użytkownika.
- **Baza danych jest oznaczona „Brak”:** MariaDB już jej nie ma, na przykład dlatego, że usunęła ją witryna. Jej dane wracają z kopii zapasowej. **Nowe hasło** utworzy ją od nowa, ale pustą.
