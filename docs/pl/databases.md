# Bazy danych

Witryna może mieć bazy danych w MariaDB i w PostgreSQL. Każda ma własnego użytkownika. Kopie zapasowe, przywracanie i usuwanie obejmują ją razem z witryną.

## MariaDB czy PostgreSQL

Dla WordPressa i większości aplikacji PHP wybierz MariaDB. PostgreSQL wybierz tylko wtedy, gdy aplikacja go wymaga albo zalecają go jej autorzy. Panel nie potrafi zamienić bazy jednego rodzaju na drugi, więc wybierz, zanim ją wypełnisz.

Na początku na serwerze nie ma żadnego z tych dwóch programów. Panel pyta o instalację, gdy potrzebuje go pierwsza baza danych. Potem program zostaje na serwerze i jest aktualizowany jak wszystko inne.

| | MariaDB | PostgreSQL |
|---|---|---|
| Ile ich jest | jedna dla wszystkich witryn | osobny dla każdej witryny, która ma w nim bazę |
| Na dysku, bez żadnych danych | około 400 MB | około 120 MB i jeszcze 40 MB na każdą taką witrynę |
| W pamięci, gdy nikt nie korzysta | około 200 MB | około 20 MB na każdą taką witrynę |
| Przy przeciążeniu przez jedną witrynę | mogą czekać też inne | czeka tylko ona sama |

## Tworzenie bazy danych

1. Otwórz witrynę i przejdź do zakładki **Bazy danych**.
2. Rozwiń **Dodaj bazę danych**, jeśli jest zwinięte, i wybierz **Rodzaj**.
3. Wpisz nazwę i użytkownika i wybierz **Utwórz**. Dozwolone są małe litery, cyfry i `_`, a na początku musi być litera. Ta sama nazwa może być na serwerze tylko raz, niezależnie od rodzaju.
4. Jeśli na serwerze nie ma jeszcze MariaDB albo PostgreSQL, następna strona o to pyta. Wybierz **Zainstaluj MariaDB** albo **Zainstaluj PostgreSQL**. Trwa to około minuty, a witryny działają dalej. Potem na stronie operacji wybierz **Utwórz bazę danych**: formularz jest już wypełniony, więc wystarczy jeszcze raz wybrać **Utwórz**.
5. Od razu skopiuj hasło. Panel go nie przechowuje i pokazuje je tylko na tej stronie.

Twoja aplikacja potrzebuje tych danych:

| Ustawienie | MariaDB | PostgreSQL |
|---|---|---|
| Host | `127.0.0.1` | `127.0.0.1` |
| Port | `3306` | `5432` |
| Gniazdo (socket), tylko jeśli aplikacja o nie pyta | `/run/mysqld/mysqld.sock` | brak |
| Baza danych, użytkownik i hasło | takie, jak pokazała strona | takie, jak pokazała strona |

Zakładka **Bazy danych** pokazuje host i port pod listą. Nazwa i użytkownik są w wierszu bazy danych. Strona [Laravel](laravel.md#from-an-empty-site-to-laravel) ma gotowe wiersze dla obu rodzajów, a [WordPress](wordpress.md) potrzebuje MariaDB. Przy MariaDB działa też `localhost`: PHP łączy się wtedy przez gniazdo.

**Dla PostgreSQL PHP potrzebuje rozszerzenia.** Jeśli wersja PHP tej witryny nie ma jeszcze **pgsql**, zakładka o tym mówi i prowadzi na stronę **PHP**, gdzie je dodasz.

**Dla aplikacji za [odwrotnym proxy](sites.md#a-reverse-proxy) PostgreSQL ma inny port.** Taka aplikacja jest osobną usługą, a nie częścią witryny, więc port 5432 jej tam nie zaprowadzi. Weź port, który pokazuje zakładka. Po przywróceniu na innym serwerze jest on inny.

Użytkownik może w tej bazie wszystko, a poza nią nic. Witryna może mieć 20 baz danych, licząc oba rodzaje razem.

### Rozszerzenia PostgreSQL

Użytkownik bazy może dodawać te, które sam PostgreSQL uznaje za bezpieczne, na przykład `citext`, `hstore`, `pg_trgm`, `pgcrypto`, `unaccent` i `uuid-ossp`. Większość aplikacji robi to sama. Nie ma tu rozszerzeń, które nie należą do samego PostgreSQL, takich jak PostGIS i pgvector.

Przez SSH witryna może też być użytkownikiem `postgres`, czyli administratorem swojego PostgreSQL. Nie dodawaj w ten sposób niczego do bazy danych, na przykład rozszerzenia `dblink`: byłoby w kopiach zapasowych, ale takiej bazy panel nie umiałby przywrócić.

## Utracone hasło

Wybierz **Nowe hasło** obok bazy danych. Programy ze starym hasłem od razu tracą połączenie, więc zaraz potem wpisz nowe w ich konfiguracji.

## Kopiowanie danych

Zaloguj się poleceniem z zakładki **SSH** tej witryny. Pierwsze z poleceń poniżej zapisuje bazę danych do pliku, a drugie wczytuje taki plik, na przykład z witryny, którą tu przenosisz. Zamiast `USER` wpisz użytkownika bazy danych, a zamiast `DATABASE` jej nazwę. Dla MariaDB:

```sh
mariadb-dump --single-transaction --routines --events -u USER -p DATABASE > dump.sql
mariadb -u USER -p DATABASE < dump.sql
```

Dla PostgreSQL:

```sh
pg_dump --clean --if-exists --no-owner -h 127.0.0.1 -U USER DATABASE > dump.sql
psql -h 127.0.0.1 -U USER DATABASE < dump.sql
```

Każde pyta o hasło bazy danych. Plik skopiuj przez SFTP, a potem go usuń. Nigdy nie umieszczaj go w katalogu publicznym.

## Program do baz danych na Twoim komputerze

Program na Twoim komputerze łączy się z Twoimi bazami danych przez SSH, z dowolnego adresu i z Twoim kluczem. To najbezpieczniejszy sposób, więc [bezpośredni dostęp](#direct-access) wybierz tylko dla programu, który tego nie potrafi.

1. Dodaj swój klucz na zakładce **SSH** tej witryny, jeśli jeszcze go tam nie ma.
2. Na zakładce **Bazy danych** rozwiń **Program do baz danych** w części **Przez SSH**. Są tam wartości, o które pytają programy takie jak TablePlus, DBeaver, HeidiSQL, MySQL Workbench i pgAdmin, a przy każdej przycisk, który ją kopiuje.
3. Wartości pod „SSH” wpisz tam, gdzie program pyta o połączenie SSH, i wskaż tam swój klucz prywatny, czyli plik bez `.pub`. W TablePlus wybierz „Over SSH” i zaznacz „Use SSH key”. W DBeaver wybierz znak plusa, a potem „SSH”. W HeidiSQL otwórz zakładkę „SSH tunnel” i zaznacz „Use SSH tunnel”. W MySQL Workbench wybierz metodę połączenia „Standard TCP/IP over SSH”. Nie ma tam pola na port SSH: jeśli nie jest to 22, dopisz go po serwerze, na przykład `panel.example.com:2222`. W pgAdmin otwórz zakładkę „SSH Tunnel”.
4. Wartości pod „MariaDB” albo „PostgreSQL” wpisz w zwykłych polach połączenia, razem z hasłem użytkownika bazy danych. Serwerem jest tam `127.0.0.1`: `localhost` zostanie odrzucony.

Jeśli Twój program nie ma pól dla SSH, rozwiń **Inny program**, skopiuj polecenie, wykonaj je na swoim komputerze i nie przerywaj go. Potem połącz program z `127.0.0.1` i portem, który jest pod poleceniem: `3307` dla MariaDB i `5433` dla PostgreSQL. Użytkownik i hasło są te same, co w bazie danych.

## Bezpośredni dostęp

Inny serwer albo program, który nie potrafi łączyć się przez SSH, może połączyć się z bazą danych bez niego, z podanych adresów:

1. Na zakładce **Bazy danych** wybierz **Włącz** obok bazy danych w części **Bezpośredni dostęp**.
2. Wpisz adresy. Ten, z którego teraz korzystasz, już tam jest. Adres domowego łącza często się zmienia: wtedy łącz się przez SSH.
3. Wybierz, co wolno. **Tylko czytać** wystarczy do raportów i do przeglądania.
4. Wybierz **Dalej**. Następna strona mówi, co się stanie, i prosi o kod. Przy pierwszej bazie, którą otwierasz, trzeba ponownie uruchomić MariaDB albo PostgreSQL tej witryny, zobacz [niżej](#what-differs-between-the-two).
5. Od razu skopiuj hasło. Jest pokazywane tylko raz, przy pierwszym włączeniu, i nie zmienia się, gdy wyłączysz dostęp i włączysz go ponownie. Jeśli hasło może znać ktoś inny, wybierz **Nowe hasło**, zanim włączysz dostęp ponownie: działa to także wtedy, gdy jest wyłączony. Użytkownik to nazwa bazy danych z dopiskiem `-remote`. Użytkownik i hasło aplikacji się nie zmieniają.
6. Wpisz wartości w programie: są pod przyciskiem **Zmień** w wierszu bazy danych, a przy każdej jest przycisk, który ją kopiuje. Włącz w programie SSL, bo bez tego nikt nie uzyska dostępu. W DBeaver i HeidiSQL jest na początku wyłączone: oba mają w ustawieniach połączenia zakładkę „SSL”.

Aby zmienić adresy, wybierz **Zmień** obok bazy danych. Są tam też **Nowe hasło** i **Wyłącz**. Jeśli ktoś coś przez to traci, jego połączenia zostają przerwane. Razem z nimi mogą się przerwać połączenia innych, także z innymi bazami danych, ale oni od razu połączą się ponownie.

Co warto wiedzieć:

- **Potrzebna jest zapora.** Tylko ona chroni przed połączeniami z innych adresów. Dopóki jest wyłączona albo wpuszcza wszystkich, bezpośredni dostęp jest zamknięty. Gdy to naprawisz, otworzy się sam w ciągu minuty. Tak samo jest, gdy panel nie może sprawdzić zapory: w wierszu jest wtedy **Zamknięty** wraz z powodem. Jeśli jest tam **Nie wiadomo**, reguła, którą ktoś dodał przez `ufw`, może wpuszczać na ten port także innych: jest na stronie **Zapora** w części **Inne reguły**.
- **Program może sprawdzać serwer.** Samo SSL chroni przed podsłuchem, ale nie zauważy, jeśli ktoś podszyje się pod Twój serwer. Zobacz [Sprawdzanie certyfikatu](#checking-the-certificate).
- **Działa także wtedy, gdy witryna jest wyłączona.** Aby zamknąć też ten dostęp, wybierz **Wyłącz** obok bazy danych.
- **Dowiesz się, gdy nie działa.** Jeśli przez dłużej niż minutę lub dwie nikt nie może się połączyć, choć dostęp jest włączony, albo ktoś może nadal go mieć, choć jest wyłączony, zobaczysz to na stronie **Pulpit** i dostaniesz [maila](notifications.md).
- **Witryna może zobaczyć, kto się łączy.** Wyzwalacz w bazie danych może zapisać, z jakiego adresu ktoś coś zmienił. Może to zrobić także ten, kto włamie się do witryny.

### Czym się różnią

| | MariaDB | PostgreSQL |
|---|---|---|
| Port | 3306 dla wszystkich witryn | inny dla każdej witryny. Jest pod przyciskiem **Zmień** |
| Gdy otwierasz pierwszą bazę | MariaDB uruchamia się ponownie i przez kilka sekund żadna witryna na serwerze nie połączy się ze swoją bazą | ponownie uruchamia się tylko PostgreSQL tej witryny, a inne witryny tego nie zauważą |
| Gdy zamykasz ostatnią | nic nie uruchamia się ponownie | PostgreSQL tej witryny jeszcze raz uruchamia się ponownie |
| Dokąd prowadzi wpisany adres | do logowania w każdej bazie z bezpośrednim dostępem | tylko do bazy, przy której go wpisano |
| Ile adresów i sieci | 32 dla jednej bazy i 100 na całym serwerze | 32 dla jednej bazy i 100 w całej witrynie |

W MariaDB:

- **Gdy ktoś ma stracić dostęp na dobre, wybierz też Nowe hasło.** Usunięcie jego adresu z listy nie wystarczy: może on być jeszcze na liście innej bazy danych, a z MariaDB łączy się też każda witryna na tym serwerze.
- **To, co powstało przez bezpośredni dostęp, potrzebuje jego praw.** Dotyczy to widoków, wyzwalaczy, procedur i zdarzeń. Dopóki istnieją, nie można zmienić dostępu na **Tylko czytać**: operacja podaje ich nazwy. Najpierw utwórz je ponownie jako użytkownik aplikacji.

W PostgreSQL:

- **Tylko czytać pokazuje każdy wiersz.** Tak jest też w tabelach z regułami dla wierszy, które aplikacja mogła utworzyć celowo: nie dawaj tego dostępu nikomu, kto nie może widzieć wszystkiego. Funkcja aplikacji, która sama coś zmienia (`SECURITY DEFINER`), nadal to robi.
- **Witryna może otworzyć swój PostgreSQL szerzej.** Kto się do niej włamie, może wpuścić do niego innych, także bez hasła, ale tylko z wpisanych przez Ciebie adresów i tylko do danych tej witryny.
- **Port należy do tej witryny na tym serwerze.** Po przywróceniu na innym serwerze albo po przywróceniu usuniętej witryny bezpośredni dostęp jest wyłączony. Gdy go znowu włączysz, port, hasło i certyfikat będą inne, więc wpisz je w programach od nowa.

### Sprawdzanie certyfikatu

Panel tworzy certyfikat, który nie zmienia się przez dziesięć lat: jeden dla MariaDB i po jednym dla PostgreSQL każdej witryny. Program, który go zna, łączy się tylko z Twoim serwerem:

1. Pod przyciskiem **Zmień** w wierszu bazy danych wybierz **Pobierz** obok **Certyfikat CA**. W tym pliku nie ma nic tajnego.
2. Wskaż ten plik w programie i włącz w nim sprawdzanie. Wskaż go tylko w programie: Twój komputer nie musi mu ufać.

| Program | Gdzie wskazać plik | Co wybrać |
|---|---|---|
| TablePlus | „CA Cert” obok „SSL keys” | tryb SSL „VERIFY-SERVER-CERT” albo „VERIFY-CA”, gdy połączenie jest typu MySQL |
| DBeaver | „CA certificate” na zakładce „SSL” | „Verify server certificate” |
| HeidiSQL | „SSL CA certificate” na zakładce „SSL” | sprawdzanie CA |
| MySQL Workbench | „SSL CA File” na zakładce „SSL” | „Require and Verify CA” w polu „Use SSL” |
| pgAdmin | „Root certificate” na zakładce „Parameters” | „verify-ca” w polu „SSL mode” |
| `psql` w wierszu poleceń | `sslrootcert=simple-panel-ca.pem` | `sslmode=verify-ca` |
| `mariadb` w wierszu poleceń | `--ssl-ca=simple-panel-ca.pem` | `--ssl-verify-server-cert` |

Jeśli program porównuje też nazwę, łącz się z domeną panelu. Gdy panel nie ma domeny, w certyfikacie są adresy, które serwer ma w chwili jego utworzenia. Nie ma w nim adresu dodanego później ani takiego, który zna tylko Twój dostawca: przy takim adresie wybierz sprawdzanie bez nazwy.

Panel tworzy nowy certyfikat na miesiąc przed końcem ważności starego, gdy panel dostaje inną domenę, gdy bez domeny zmienia się główny adres serwera albo gdy serwer został zainstalowany od nowa. Pobierz go wtedy ponownie. Jeśli obok **Certyfikat CA** jest napisane, że będzie dostępny po następnym uruchomieniu MariaDB, to MariaDB używa jeszcze własnego certyfikatu, który zmienia się przy każdym uruchomieniu: tak jest, gdy bezpośredni dostęp był włączony, zanim panel miał wersję 0.8.1. MariaDB możesz uruchomić ponownie na stronie **Serwer**, gdy będzie Ci to pasować.

Klient `mariadb` od wersji 11.4 sprawdza serwer za pomocą hasła także bez tego pliku.

## Inne bazy danych

Aplikacja może też używać bazy danych, którą panel nie zarządza, na przykład MongoDB na tym serwerze albo PostgreSQL na osobnym serwerze. Nowa witryna na początku nie może się z nią połączyć i dostaje „Connection refused”, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). Zezwól na to połączenie na zakładce **Sieć** tej witryny:

- **Na tym serwerze:** port tej bazy, na przykład 27017.
- **W kontenerze na tym serwerze:** port, który publikuje kontener, a w aplikacji `127.0.0.1` jako host. Publiczny adres serwera do tego nie działa.
- **Na innym serwerze w sieci prywatnej:** jego adres i port. Adresy Tailscale, z `100.64.0.0/10`, też liczą się jako sieć prywatna.

Baza danych w internecie niczego nie wymaga.

### Własny PostgreSQL albo MariaDB na tym serwerze

Panel nigdy ich nie rusza. Umieść je w kontenerze, bo wtedy panel nadal może zainstalować swoje:

- **PostgreSQL w kontenerze:** opublikuj go pod `127.0.0.1` na innym porcie niż 5432, na przykład 5433, i zezwól na ten port na zakładce **Sieć**. Przy porcie 5432 witryna ma albo ten wyjątek, albo bazy danych w PostgreSQL panelu, a panel odmawia drugiej z tych rzeczy: witryna z taką bazą pod `127.0.0.1` z tym portem zawsze trafia do swojego.
- **MariaDB albo MySQL w kontenerze:** opublikuj je na innym porcie niż 3306, na przykład 3307, i zezwól na ten port. Port 3306 jest dla MariaDB panelu, której nie można zainstalować, dopóki zajmuje go coś innego.
- **Z pakietów:** panel nie instaluje wtedy obok swojego serwera tego samego rodzaju, dla żadnej witryny, i podaje nazwę pakietu, który w tym przeszkadza.

### Silniki MariaDB, które łączą się z innymi serwerami

Jeśli włączysz któryś z nich, na przykład FEDERATED, CONNECT albo SPIDER, każda witryna z bazą danych w MariaDB może przez niego połączyć się ze wszystkim, z czym łączy się MariaDB. Te silniki są wyłączone, dopóki ich nie włączysz.

## Usuwanie bazy danych

Rozwiń **Usuń bazę danych** pod listą, wybierz bazę, wpisz jej nazwę i wybierz **Dalej**. Następna strona mówi, co przepadnie, i prosi o kod. To usuwa bazę danych ze wszystkimi danymi i jej użytkownika. Wszystko, co nadal jej używa, pokazuje od tej pory błędy, więc najpierw usuń ją z konfiguracji aplikacji. To, co było w niej przy ostatniej kopii zapasowej witryny, można [przywrócić](backups.md#restoring-a-site), dopóki ta kopia jest przechowywana.

Gdy usuniesz ostatnią bazę danych witryny w PostgreSQL, znika też jej PostgreSQL, chyba że witryna utworzyła w nim inne bazy, których panel nie ma na liście. MariaDB i programy PostgreSQL zostają na serwerze.

## Gdy baza danych nie działa

- **„Access denied” albo „password authentication failed”:** użytkownik, hasło albo nazwa w konfiguracji aplikacji są błędne.
- **„could not find driver”:** PHP tej witryny nie ma rozszerzenia **pgsql**. Dodaj je na stronie **PHP**.
- **„Connection refused” pod `127.0.0.1` z portem 5432:** witryna nie ma bazy danych w PostgreSQL albo jej PostgreSQL nie działa. Aplikacja za odwrotnym proxy potrzebuje innego portu, który pokazuje zakładka.
- **„Can't connect”, „Connection refused” albo przekroczony czas z innego adresu:** adresu nie ma na liście w części **Bezpośredni dostęp** albo się zmienił. W przypadku PostgreSQL sprawdź też port. Jeśli coś jest nie tak na serwerze, mówi o tym wiersz tej bazy danych, także gdy zapora nie ma reguł dla IPv6: wpisz wtedy adres IPv4.
- **„Access denied” albo „no pg_hba.conf entry” z innego adresu:** w programie wyłączone jest SSL albo użytkownik, hasło lub nazwa bazy są błędne. Nazwa użytkownika kończy się na `-remote`. Jeśli MariaDB mówi, że konto jest zablokowane, wyłączony jest bezpośredni dostęp albo zapora.
- **„Too many connections” albo „remaining connection slots are reserved”:** zakładka mówi, ile połączeń może być naraz. PHP potrzebuje zwykle po jednym na każde jednoczesne żądanie. W MariaDB każdy użytkownik ma własną liczbę. Bazy danych witryny dzielą się tym, co może mieć jedna witryna, więc przy wielu bazach jest to mniej, a bezpośredni dostęp liczy się jako jeszcze jedna. W PostgreSQL wszyscy użytkownicy witryny mają jedną wspólną liczbę.
- **MariaDB albo PostgreSQL nie odpowiada:** strona **Serwer** mówi, czy działa, i ma przycisk do uruchomienia. Jeśli działa, może mieć tylko dużo pracy: załaduj zakładkę ponownie po minucie. Serwer pyta każdą z tych usług co minutę, a jeśli któraś nie odpowie dwa razy z rzędu, widać to na stronie **Pulpit**, a jeśli dostajesz [maile](notifications.md), także w mailu. **Uruchom ponownie** na stronie **Serwer** kończy wszystko, co ją zajmuje. MariaDB, która nie odpowiada i nie zakończy się w ciągu minuty, zostaje zabita i naprawia swoje dane przy następnym uruchomieniu. MariaDB nie uruchamia się ponownie, dopóki trwa kopia zapasowa, przywracanie albo aktualizacja, a PostgreSQL witryny, dopóki trwa kopia zapasowa, przywracanie albo zmiana tej witryny.
- **PostgreSQL witryny już nie działa, także po ponownym uruchomieniu:** [przywróć bazy danych](backups.md#restoring-a-site) witryny z kopii zapasowej, a dostanie ona nowy PostgreSQL. Jeśli nie ma kopii albo chcesz taką bazę usunąć, przenieś jej dane na serwerze w inne miejsce. W obu poleceniach `USER` to użytkownik systemowy witryny, którego pokazuje zakładka **SSH**: `sudo systemctl stop sp-postgresql-USER`, a potem `sudo mv /var/lib/simple-panel/postgresql/USER /root/`. Następnie usuń bazę danych w panelu. Dlaczego nie działa, mówi jej log: `sudo journalctl -u sp-postgresql-USER`.
- **„No space left on device”:** dysk jest pełny. PostgreSQL odmawia wtedy wszystkiego, co potrzebuje więcej miejsca, albo się zatrzymuje, a jeśli serwer uruchomi się w tym czasie ponownie, nie wystartuje. Wystarczy [zrobić miejsce](backups.md#the-disk-is-full): w ciągu minuty lub dwóch PostgreSQL sam zacznie działać dalej, ze wszystkim, co wcześniej potwierdził.
- **Baza danych jest oznaczona „Niekompletna”:** jej tworzenie zostało przerwane albo panel nie mógł zapisać, że się skończyło. **Nowe hasło** je dokończy.
- **Baza danych jest oznaczona „Nieusunięta”:** jej ostatnie usuwanie się nie udało albo zostało przerwane. Jej użytkownika może już nie być, a wtedy programy dostają „Access denied”. Usuń ją ponownie albo ją zachowaj: **Nowe hasło** przywraca użytkownika.
- **Baza danych jest oznaczona „Brak”:** serwer już jej nie ma, na przykład dlatego, że usunęła ją witryna. Jej dane wracają z kopii zapasowej. **Nowe hasło** utworzy ją od nowa, ale pustą.
