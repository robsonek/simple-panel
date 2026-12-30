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

MariaDB przyjmuje połączenia tylko z samego serwera. Program na Twoim komputerze łączy się z nią przez SSH:

1. Dodaj swój klucz na zakładce **SSH** tej witryny, jeśli jeszcze go tam nie ma.
2. Na zakładce **Bazy danych** rozwiń **Program do baz danych** w części **Przez SSH**. Są tam wartości, o które pytają programy takie jak TablePlus, DBeaver, HeidiSQL i MySQL Workbench, a przy każdej przycisk, który ją kopiuje.
3. Wartości pod „SSH” wpisz tam, gdzie program pyta o połączenie SSH, i wskaż tam swój klucz prywatny, czyli plik bez `.pub`. W TablePlus wybierz „Over SSH” i zaznacz „Use SSH key”. W DBeaver wybierz znak plusa, a potem „SSH”. W HeidiSQL otwórz zakładkę „SSH tunnel” i zaznacz „Use SSH tunnel”. W MySQL Workbench wybierz metodę połączenia „Standard TCP/IP over SSH”. Nie ma tam pola na port SSH: jeśli nie jest to 22, dopisz go po serwerze, na przykład `panel.example.com:2222`.
4. Wartości pod „Baza danych” wpisz w zwykłych polach połączenia, razem z hasłem użytkownika bazy danych. Serwerem jest tam `127.0.0.1`: `localhost` zostanie odrzucony.

Jeśli Twój program nie ma pól dla SSH, rozwiń **Inny program**, skopiuj polecenie, wykonaj je na swoim komputerze i nie przerywaj go. Potem połącz program z `127.0.0.1`, port `3307`, używając użytkownika i hasła bazy danych.

## Inne bazy danych

Panel zarządza tylko MariaDB. Aplikacja może jednak używać innej bazy danych, na przykład PostgreSQL, który instalujesz na tym serwerze, albo bazy na osobnym serwerze. Nowa witryna na początku nie może się z nią połączyć i dostaje „Connection refused”, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). Przy PostgreSQL pojawia się wtedy pytanie „Is the server running on that host and accepting TCP/IP connections?”, chociaż serwer bazy działa. Zezwól na to połączenie na zakładce **Sieć** tej witryny:

- **Na tym serwerze:** port tej bazy, na przykład 5432.
- **W kontenerze na tym serwerze:** port, który publikuje kontener, a w aplikacji `127.0.0.1` jako host. Publiczny adres serwera do tego nie działa.
- **Na innym serwerze w sieci prywatnej:** jego adres i port. Adresy Tailscale, z `100.64.0.0/10`, też liczą się jako sieć prywatna.

Baza danych w internecie niczego nie wymaga.

Jeśli włączysz silnik MariaDB, który łączy się z innymi serwerami, taki jak FEDERATED, CONNECT albo SPIDER, każda witryna z bazą danych może przez niego połączyć się ze wszystkim, z czym łączy się MariaDB, także gdy jej sieć jest zamknięta. Te silniki są wyłączone, dopóki ich nie włączysz.

## Usuwanie bazy danych

Rozwiń **Usuń bazę danych** pod listą, wybierz bazę, wpisz jej nazwę i wybierz **Dalej**. Następna strona mówi, co przepadnie, i prosi o kod. To usuwa bazę danych ze wszystkimi danymi i jej użytkownika. Wszystko, co nadal jej używa, pokazuje od tej pory błędy, więc najpierw usuń ją z konfiguracji aplikacji. To, co było w niej przy ostatniej kopii zapasowej witryny, można [przywrócić](backups.md#restoring-a-site), dopóki ta kopia jest przechowywana.

## Gdy baza danych nie działa

- **„Access denied”:** użytkownik, hasło albo nazwa w konfiguracji aplikacji są błędne.
- **„Too many connections”:** zakładka mówi, ile połączeń może mieć naraz każdy użytkownik. Bazy danych witryny dzielą się tym, co może mieć jedna witryna, więc przy wielu bazach jest to mniej. PHP potrzebuje zwykle po jednym połączeniu na każde jednoczesne żądanie.
- **MariaDB nie odpowiada:** strona **Serwer** mówi, czy MariaDB działa, i pozwala ją uruchomić. Jeśli działa, może być tylko zajęta: załaduj zakładkę ponownie po minucie.
- **Baza danych jest oznaczona „Niekompletna”:** jej tworzenie zostało przerwane albo panel nie mógł zapisać, że się skończyło. **Nowe hasło** je dokończy.
- **Baza danych jest oznaczona „Nieusunięta”:** jej ostatnie usuwanie się nie udało albo zostało przerwane. Jej użytkownika może już nie być, a wtedy programy dostają „Access denied”. Usuń ją ponownie albo ją zachowaj: **Nowe hasło** przywraca użytkownika.
- **Baza danych jest oznaczona „Brak”:** MariaDB już jej nie ma, na przykład dlatego, że usunęła ją witryna. Jej dane wracają z kopii zapasowej. **Nowe hasło** utworzy ją od nowa, ale pustą.
