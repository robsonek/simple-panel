# WordPress

Panel przygotowuje witrynę dla WordPressa, ale go nie instaluje. Oto kroki od pustej witryny do działającej. Zamiast `example.com` wpisz swoją domenę.

Najpierw skieruj DNS domeny na serwer. Witryna sama dostanie wtedy certyfikat z Let's Encrypt. Do tego czasu przeglądarki ostrzegają przed certyfikatem, który wystawił serwer.

Jeśli witryna ma inny katalog publiczny niż `public`, użyj go w poleceniach.

## Od pustej witryny do WordPressa

1. **Witryna.** Otwórz **Witryny**, wybierz **Dodaj witrynę**, wpisz domenę i wybierz **WordPress**.

2. **Twój klucz.** Na zakładce **SSH** tej witryny dodaj swój publiczny klucz SSH. Strona pokaże potem polecenie, którym się logujesz.

3. **Baza danych.** Utwórz ją na zakładce **Bazy danych**, jako rodzaj wybierz **MariaDB**. Zanotuj jej nazwę, użytkownika i hasło, które jest pokazywane tylko raz.

4. **Pliki.** Zaloguj się poleceniem z zakładki **SSH**. Jesteś w katalogu witryny. To polecenie pobiera WordPressa do jej katalogu publicznego:

   ```sh
   curl -sS https://wordpress.org/latest.tar.gz | tar xz --strip-components=1 -C public
   ```

   Możesz też skopiować pliki do `public` przez SFTP, na przykład pliki witryny, którą tu przenosisz.

   **Zaraz potem wykonaj krok 5.** Do tego czasu każdy, kto otworzy witrynę, może zainstalować WordPressa dla siebie i uruchamiać w niej własne programy, a są roboty, które właśnie po to szukają nowych domen. Jeśli nie możesz od razu przejść dalej, ustaw hasło na zakładce **Dostęp**, zanim skopiujesz pliki. To samo dotyczy plików innej witryny bez jej `wp-config.php`.

5. **Instalacja.** Otwórz `https://example.com/`. WordPress pyta o bazę danych: wpisz to, co masz zanotowane, a jako host zostaw `localhost`. Wtyczki, motywy i aktualizacje działają potem bez FTP, bo pliki należą do użytkownika witryny.

6. **WP-Cron.** WordPress wykonuje swoje zaplanowane czynności, takie jak publikacja wpisów o ustalonej porze, tylko wtedy, gdy ktoś otworzy stronę. Aby wykonywały się na czas, wstaw ten wiersz do `public/wp-config.php`, nad komentarzem, który mówi, żeby dalej już nic nie zmieniać („stop editing”):

   ```php
   define('DISABLE_WP_CRON', true);
   ```

   Potem przejdź do zakładki **Cron**, wybierz **Wypełnij formularz dla crona WordPressa** i potwierdź zadanie kodem. Co 5 minut wykonuje ono to polecenie:

   ```sh
   php public/wp-cron.php
   ```

## Przenoszenie istniejącej witryny

1. Wykonaj kroki 1–3 opisane wyżej. Jeśli baza danych będzie mieć tę samą nazwę co wcześniej, później będzie mniej do zmiany.
2. Wyeksportuj bazę danych u poprzedniego dostawcy, na przykład w phpMyAdminie.
3. Ustaw hasło na zakładce **Dostęp**, zanim cokolwiek skopiujesz.
4. Skopiuj pliki do `public` przez SFTP, wszystkie oprócz `wp-config.php`. W kopii tego pliku wpisz nazwę, użytkownika i hasło nowej bazy danych, z hostem `localhost`, i skopiuj ją na końcu.
5. Skopiuj eksport do katalogu witryny, nie do `public`. Zaloguj się przez SSH i wczytaj go poniższym poleceniem, które usuwa plik, jeśli wczytał się cały. Zamiast `USER` wpisz użytkownika bazy danych, a zamiast `DATABASE` jej nazwę. Polecenie pyta o hasło bazy danych:

   ```sh
   mariadb -u USER -p DATABASE < dump.sql && rm dump.sql
   ```

6. Obejrzyj witrynę, a potem usuń hasło na zakładce **Dostęp**.

Aby obejrzeć witrynę przed zmianą DNS, dodaj jej nazwę do pliku `hosts` na swoim komputerze, z adresem nowego serwera.

## Inna nazwa witryny

WordPress ma swój adres w bazie danych. Gdy [zmienisz nazwę witryny](sites.md#another-name-for-a-site), jego linki nadal prowadzą do starej. Strona operacji pokazuje polecenia z Twoimi nazwami. Zaloguj się przez SSH i wpisz je. Tutaj `OLD` i `NEW` oznaczają nazwy, a w `OLD` przed każdą kropką jest `\`:

```sh
curl -sSfLO https://raw.githubusercontent.com/wp-cli/builds/gh-pages/phar/wp-cli.phar
php wp-cli.phar --path=public search-replace '//OLD(?![\w-]|\.\w)' '//NEW' --regex --all-tables-with-prefix --skip-columns=guid
php wp-cli.phar --path=public cache flush
```

Pierwsze pobiera WP-CLI, program WordPressa do wiersza poleceń. Drugie zmienia adres we wszystkich tabelach tej witryny i mówi, w ilu miejscach. Przy dużej bazie danych może to potrwać kilka minut. Na stronie jest osobny taki wiersz dla każdej nazwy, którą WordPress może jeszcze znać, na przykład starej z `www.`. Ostatnie opróżnia pamięć podręczną WordPressa, w której też jest adres, jeśli używasz [Redisa](#a-faster-site-with-redis). Niektóre kreatory stron zapisują adresy inaczej i mają do tego własne narzędzie.

**Zrób to od razu, jeśli tylko dochodzi albo znika `www.`**, na przykład przy zmianie z `example.com` na `www.example.com`. WordPress odsyła wtedy wszystkich na nazwę, którą zna, a serwer na nową, więc nikt nie wejdzie, dopóki nie wykonasz poleceń. Przeglądarka, która była tam w tym czasie, może to pamiętać aż do wyczyszczenia jej pamięci podręcznej.

**Jeśli w `wp-config.php` jest `WP_HOME` albo `WP_SITEURL`,** zmień adres także tam: liczy się bardziej niż ten w bazie danych.

**Dla sieci witryn (multisite) te polecenia nie wystarczą.** Ma ona swoją domenę także bez `//` w tabelach `wp_blogs` i `wp_site` oraz w `wp-config.php` jako `DOMAIN_CURRENT_SITE`, i nie otworzy się, dopóki wszędzie nie będzie nowej.

Jeśli przywrócisz bazy danych z kopii zapasowej starszej niż nowa nazwa, wróci stary adres. Wtedy pomogą te same polecenia oprócz pierwszego.

## Maile

**WordPress potrzebuje tutaj wtyczki do wysyłania maili.** Sam przekazuje je programowi serwera, `sendmail`, który w witrynie nie działa, niezależnie od tego, z czym witryna może łączyć się w sieci. Zwykle zauważa to najpierw ktoś, kto zapomniał hasła. WordPress mówi wtedy, że maila nie udało się wysłać: „The email could not be sent. Your site may not be correctly configured to send emails.” W [logu PHP](logs.md) jest wtedy „mail() has sent nothing”, także jeśli na serwerze jest zainstalowany serwer poczty taki jak Postfix, zobacz [Maile](php.md#mails).

Zainstaluj wtyczkę, która wysyła maile przez SMTP, i wyślij z niej testowego maila:

- **Z dostawcą poczty:** wpisz serwer, port, użytkownika i hasło, które od niego masz. Witryna łączy się z nim przez internet, więc nie trzeba na nic zezwalać.
- **Z serwerem poczty na tym serwerze:** wpisz `127.0.0.1` i port 25, bez szyfrowania, i wyłącz to, co wtyczka nazywa „Auto TLS” albo podobnie. Nowa witryna na początku nie może połączyć się z tym portem, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches): otwórz zakładkę **Sieć** tej witryny, rozwiń **Zezwól na coś jeszcze**, wpisz 25 jako **Port tego serwera** i potwierdź to kodem.

Jeśli wtyczka mówi „Could not connect to SMTP host. Failed to connect to server”, port nie jest jeszcze dozwolony albo nie nasłuchuje na nim żaden serwer poczty. Jeśli mówi coś o certyfikacie albo o `stream_socket_enable_crypto`, „Auto TLS” jest nadal włączone.

## Szybsza witryna dzięki Redisowi

WordPress na każdej stronie pyta bazę danych o to samo. Z [Redisem](redis.md) trzyma odpowiedzi w pamięci. Najbardziej pomaga to tam, gdzie stron nie można przechowywać w całości, na przykład w sklepie albo dla zalogowanych odwiedzających.

1. Na zakładce **Redis** tej witryny wybierz **Dodaj**. Proponowane ustawienia pasują do WordPressa, a potrzebuje on tylko jednego Redisa.
2. W części **Użycie w witrynie** rozwiń **WordPress** i skopiuj pokazane wiersze do `public/wp-config.php`, nad komentarz, który mówi, żeby dalej już nic nie zmieniać („stop editing”).
3. Zainstaluj w WordPressie wtyczkę **Redis Object Cache** i wybierz „Enable Object Cache” w jej ustawieniach.

Wtyczka mówi wtedy, że jest połączona. „Flush Cache” opróżnia w niej pamięć podręczną tej witryny i żadnej innej. Zanim usuniesz Redisa z witryny, wyłącz pamięć podręczną we wtyczce i usuń te wiersze.

Redis trzyma odpowiedzi bazy danych. Pamięć podręczna stron trzyma całe, gotowe strony, więc dla większości odwiedzających WordPress nawet się nie uruchamia, i sam ją zaleca w Site Health („Stan witryny”). Wtyczka Cache Enabler działa tu obok Redisa, bez żadnych ustawień na serwerze. W sklepie wpisz w jej ustawieniach ciasteczka koszyka, pod „Cache Exclusions” i „Cookies”, bo inaczej odwiedzający mogliby zobaczyć cudzy koszyk:

```text
/^(wp-postpass|wordpress_logged_in|comment_author|woocommerce_items_in_cart|wp_woocommerce_session)_?/
```

## Obrazy i pliki PDF

WordPress zaleca rozszerzenie imagick, które nie jest zainstalowane, ale działa bez niego. Aby je dodać, otwórz stronę **PHP**, rozwiń wiersz z liczbą rozszerzeń pod swoją wersją PHP i wybierz **Dodaj** obok imagick. Dostaną je wszystkie witryny z tą wersją. Pytanie przed dodaniem mówi, co to oznacza dla witryny, która przyjmuje pliki od odwiedzających. Rozszerzenie jest bez Ghostscripta: nie powstają wtedy podglądy plików PDF, a na obrazy to nie wpływa.

## Gdy coś nie działa

- **WordPress pyta o dane FTP.** Pliki należą do innego użytkownika niż użytkownik witryny. Kopiuj je loginem z zakładki **SSH**, a nie jako administrator serwera.
- **Przesyłany plik jest za duży.** Limit to **Największy przesyłany plik (MB)** na zakładce **PHP**.
- **404 albo 403 od nginx.** Katalog publiczny witryny jest pusty albo pliki są w innym, na przykład w `public/wordpress`.
- **Maile nie dochodzą.** Zobacz [Maile](#mails).
- **„cURL error 7: Failed to connect to ... port ...: Could not connect to server”.** Wtyczka potrzebuje innej usługi na tym serwerze albo w sieci prywatnej, a nowa witryna nie może się z nią połączyć. Zakładka **Sieć** pokazuje ją w części **Ostatnio odrzucone** i tam możesz na nią zezwolić, zobacz [Gdy coś jest odrzucane](sites.md#if-something-is-refused). Sam WordPress niczego tam nie potrzebuje: aktualizacje, wtyczki i testy w Site Health działają bez zmian.
- **Wtyczka chce zmienić `.htaccess`.** Taki plik nie ma tu żadnego działania. Jeśli wtyczka proponuje dyrektywy dla nginx, zobacz [Dyrektywy dla nginx](own-settings.md#directives-for-nginx).
- Wszystko inne jest w logu, zobacz [Logi](logs.md).
