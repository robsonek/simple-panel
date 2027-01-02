# Laravel

Panel przygotowuje witrynę dla Laravela, ale go nie instaluje. Oto kroki od pustej witryny do działającej. Zamiast `example.com` wpisz swoją domenę.

To krótsza droga: zmieniasz projekt bezpośrednio na serwerze. Do projektu, nad którym pracujesz, użyj [wdrożeń](deployment.md): jedno polecenie na Twoim komputerze przenosi wtedy nową wersję na serwer, bez przerwy dla odwiedzających, a drugie cofa zmianę. Jeśli chcesz tak od początku, zrób tutaj kroki 1 i 2, utwórz bazę danych z kroku 6, przejdź na tamtą stronę i wróć tu do kroków 7 i 8.

Najpierw skieruj DNS domeny na serwer. Witryna sama dostanie wtedy certyfikat z Let's Encrypt. Do tego czasu przeglądarki ostrzegają przed certyfikatem, który wystawił serwer.

## Od pustej witryny do Laravela

1. **Witryna.** Otwórz **Witryny**, wybierz **Dodaj witrynę**, wpisz domenę i wybierz **Laravel**. Zostaw katalog publiczny `current/public`: projekt trafia do katalogu `current`, a odwiedzający widzą tylko to, co jest w jego `public`.

2. **Twój klucz.** Na zakładce **SSH** witryny dodaj swój publiczny klucz SSH. Strona pokaże potem polecenie, którym się logujesz.

3. **Composer.** Zaloguj się tym poleceniem. Trafiasz do katalogu witryny. Każda witryna ma własnego Composera, który używa jej wersji PHP:

   ```sh
   curl -sS https://getcomposer.org/installer | php
   ```

4. **Projekt.** Nowy tworzysz tak:

   ```sh
   php composer.phar create-project laravel/laravel current
   ```

   A tak pobierasz projekt, który masz w git, z jego adresem w miejsce tego poniżej. Prywatne repozytorium wymaga najpierw [klucza witryny](deployment.md#preparing-the-site):

   ```sh
   git clone https://github.com/laravel/laravel.git current
   cd current
   php ../composer.phar install --no-dev
   cp .env.example .env
   php artisan key:generate
   cd ..
   ```

   **Zaraz potem wykonaj krok 5.** Do tego czasu projekt działa z ustawieniami dla programistów, a każdy błąd pokazuje odwiedzającym fragmenty jego kodu i ustawień. Jeśli nie możesz od razu przejść dalej, ustaw najpierw hasło na zakładce **Dostęp**.

   Domyślnie serwer nie ma Node.js. Zbuduj pliki dla przeglądarki na swoim komputerze i skopiuj `public/build` na serwer.

5. **Ustawienia.** Zmień te wiersze w `current/.env`. Bez tego odwiedzający widzą szczegóły każdego błędu:

   ```ini
   APP_ENV=production
   APP_DEBUG=false
   APP_URL=https://example.com
   ```

6. **Baza danych.** Nowy projekt używa SQLite i nie potrzebuje niczego więcej. Jeśli wolisz MariaDB, utwórz bazę na zakładce **Bazy danych** i zmień te wiersze w `current/.env`. Usuń znak `#` na ich początku, a na końcu trzech ostatnich wpisz nazwę bazy, jej użytkownika i jego hasło:

   ```ini
   DB_CONNECTION=mariadb
   DB_HOST=127.0.0.1
   DB_PORT=3306
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Jeśli projekt potrzebuje PostgreSQL, wybierz go jako **Rodzaj** bazy danych. PHP potrzebuje do niego rozszerzenia **pgsql**: jeśli go brakuje, zakładka o tym mówi i prowadzi na stronę, na której je dodasz. Wiersze są wtedy takie:

   ```ini
   DB_CONNECTION=pgsql
   DB_HOST=127.0.0.1
   DB_PORT=5432
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Potem utwórz tabele, a jeśli projekt ma katalog na przesyłane pliki, udostępnij go publicznie:

   ```sh
   php current/artisan migrate --force
   php current/artisan storage:link
   ```

7. **Scheduler.** Przejdź do zakładki **Cron**, wybierz **Wypełnij formularz dla schedulera Laravela** i potwierdź zadanie kodem. Uruchamia ono co minutę poniższe polecenie, nawet gdy poprzednie uruchomienie jeszcze trwa, więc coś, co zajmuje kilka minut, nie wstrzymuje reszty:

   ```sh
   php current/artisan schedule:run
   ```

   To, co nie może działać dwa razy naraz, musi mieć w projekcie `withoutOverlapping()`.

8. **Kolejka.** Przejdź do zakładki **Programy**, wybierz **Wypełnij formularz dla workera kolejki** i potwierdź program kodem. To polecenie działa wtedy cały czas:

   ```sh
   php current/artisan queue:work --max-time=3600
   ```

   Wykonuje zadania z kolejki jedno po drugim, bez względu na to, gdzie projekt trzyma kolejkę, a co godzinę zaczyna od nowa, żeby nigdy nie potrzebować za dużo pamięci. Jeśli dwa zadania mają się wykonywać naraz, dodaj drugiego workera. Jeśli więcej, użyj [Horizon](#horizon).

Strona o [programach](programs.md) mówi, co się dzieje z zadaniem z kolejki, gdy zmienia się kod, i co zrobić, gdy program nie daje się uruchomić. Octane i Reverb nie działają, bo witryna nie może wybrać portu, na którym nasłuchuje.

### Jeśli dotąd kolejkę obsługuje zadanie crona

Może to robić także zadanie crona: `php current/artisan queue:work --stop-when-empty`. Z programem nowe zadanie z kolejki zaczyna się od razu, a nie w ciągu minuty. Aby przejść z jednego na drugie:

1. Dodaj program tak jak w kroku 8 i sprawdź, czy ma stan „Działa”.
2. Na zakładce **Cron** otwórz **Wynik i więcej** pod zadaniem crona i wybierz **Wyłącz**. Nie uruchomi się już więcej, ale uruchomienie, które trwa, może dokończyć pracę.
3. Gdy się zakończy i na zakładce nie ma już przy tym zadaniu przycisku **Zatrzymaj**, wybierz **Usuń**. Nie rób tego wcześniej: usunięcie przerywa to, co zadanie crona właśnie robi.

W tym czasie oba mogą pracować jednocześnie. Każde bierze z kolejki inne zadania, więc żadne nie wykona się dwa razy.

## Pamięć podręczna, kolejka i sesje w Redisie

Nowy projekt ma to wszystko w bazie danych i większości projektów to wystarcza. [Redis](redis.md) jest szybszy i odciąża bazę danych.

1. Na zakładce **Redis** witryny wybierz **Dodaj**. Ten jest do pamięci podręcznej. Do kolejki i sesji dodaj potem drugiego: panel proponuje dla niego **Odrzucaj nowe dane**, żeby nie znikały ani zadania, ani sesje.
2. W części **Użycie w witrynie** rozwiń wiersz „Laravel”. Są tam wiersze do `current/.env`. Wstaw je w miejsce tych, które mają takie same nazwy. Przy dwóch Redisach jest jeszcze jeden wiersz, do `config/database.php`.
3. Jeśli projekt trzyma swoje ustawienia w pamięci podręcznej, utwórz ją od nowa:

   ```sh
   php current/artisan config:cache
   ```

**Jeśli masz tylko jednego Redisa, przeczytaj ostrzeżenie nad wierszami.** Trafia do niego wszystko, co w `.env` jest ustawione na `redis`. Z takiego, który usuwa dane, mogą zniknąć sesje i zadania, a w takim, który odrzuca nowe dane, duża pamięć podręczna nie wpuszcza nowych zadań.

Po tej zmianie odwiedzający muszą zalogować się jeszcze raz. Zadania, które czekają w bazie danych, zostają w niej, więc poczekaj najpierw, aż kolejka będzie pusta. Potem `php current/artisan cache:clear` opróżnia tylko pamięć podręczną. Worker kolejki z zakładki **Programy** też potrzebuje nowych ustawień: wykonaj `simple-panel site reload`.

### Z powrotem bez Redisa

Poczekaj najpierw, aż kolejka będzie pusta. W `current/.env` ustaw `CACHE_STORE`, `SESSION_DRIVER` i `QUEUE_CONNECTION` z powrotem na `database` albo na to, co projekt miał wcześniej, i usuń wiersze, które zaczynają się od `REDIS_`. Wykonaj `php current/artisan config:cache`, bo inaczej witryna będzie dalej pytać o Redisa, oraz `simple-panel site reload`, żeby nie robiły tego też jej programy. Na zakładce **Programy** wyłącz Horizon, usuń go, gdy ma stan „Wyłączony”, i dodaj zamiast niego workera kolejki. Potem usuń Redisa na jego zakładce.

## Horizon

[Horizon](https://laravel.com/docs/horizon) wykonuje zadania z kolejki tyloma workerami, na ile jest pracy, i ma stronę, która je pokazuje. Potrzebuje kolejki w Redisie.

1. [Dodaj Redisa](#a-cache-a-queue-and-sessions-in-redis) do witryny. Dla kolejki potrzebny jest taki, który odrzuca nowe dane. Sprawdź też, czy w `.env` jest `QUEUE_CONNECTION=redis`.
2. Dodaj Horizon do projektu. Jeśli używasz [wdrożeń](deployment.md), wykonaj `composer require laravel/horizon` i `php artisan horizon:install` na swoim komputerze, zatwierdź w git to, co się zmieniło, i wdróż. W przeciwnym razie wykonaj to na serwerze:

   ```sh
   cd current
   php ../composer.phar require --update-no-dev laravel/horizon
   php artisan horizon:install
   cd ..
   ```

3. Jeśli projekt trzyma swoje ustawienia w pamięci podręcznej, utwórz ją od nowa poleceniem `php current/artisan config:cache`.
4. Na zakładce **Programy** witryny rozwiń **Dodaj program**, jeśli jest zwinięte, wybierz **Wypełnij formularz dla Horizon** i potwierdź to kodem. To polecenie działa wtedy cały czas:

   ```sh
   php current/artisan horizon
   ```

5. Jeśli na zakładce jest worker kolejki, jego pracę wykonuje teraz Horizon. Odznacz **Włączony** na stronie workera, żeby dokończył bieżące zadanie, i usuń go, gdy ma stan „Wyłączony”. Zadanie crona, które obsługuje kolejkę, usuwa się [w taki sam sposób](#if-a-cron-job-does-the-queue-so-far).

Strona Horizon to `/horizon`. Przy `APP_ENV=production` nikt nie może jej otworzyć, nawet Ty, dopóki nie wskażesz, komu wolno: miejsce na to jest w `app/Providers/HorizonServiceProvider.php`, a wpisuje się tam adresy e-mail użytkowników, którzy mogą zalogować się do witryny.

W `config/horizon.php` jest napisane, ilu ma być workerów. Każdy potrzebuje tyle pamięci co proces PHP, a wszyscy dzielą pamięć witryny.

Nigdy nie potrzebujesz `horizon:terminate`: `simple-panel site reload` i **Uruchom ponownie** robią to samo i czekają na zadania. Nie zmieniaj `fast_termination` w `config/horizon.php`: ma być wyłączone, tak jak jest.

## Maile

Nowy projekt nie wysyła maili. Ma w `.env` wiersz `MAIL_MAILER=log` i zapisuje je w `storage/logs/laravel.log`, także te o zapomnianym haśle, a nikt nie widzi błędu.

**Z dostawcą poczty:** ustaw `MAIL_MAILER=smtp`, a w `MAIL_HOST`, `MAIL_PORT`, `MAIL_USERNAME` i `MAIL_PASSWORD` wpisz to, co od niego masz. Witryna łączy się z nim przez internet, więc nie trzeba na nic zezwalać.

**Z serwerem poczty na tym serwerze,** na przykład z Postfixem: wstaw te wiersze w miejsce wszystkich, które zaczynają się od `MAIL_`, oprócz `MAIL_FROM_ADDRESS` i `MAIL_FROM_NAME`:

```ini
MAIL_MAILER=smtp
MAIL_URL="smtp://127.0.0.1:25?auto_tls=false"
```

Bez `auto_tls=false` Laravel wymaga certyfikatu dla `127.0.0.1`, a takiego nie ma żaden serwer poczty. Nowa witryna nie ma na początku dostępu do tego portu: otwórz jej zakładkę **Sieć**, rozwiń **Zezwól na coś jeszcze**, wpisz 25 w części **Port tego serwera** i potwierdź to kodem. Do tego czasu w `storage/logs/laravel.log` jest „Unable to connect to 127.0.0.1:25 (Connection refused)”. Maile, które miała wtedy wysłać kolejka, się nie udały, a `php current/artisan queue:retry all` wykonuje jeszcze raz wszystkie nieudane zadania.

`MAIL_MAILER=sendmail` nie działa w witrynie. Po każdej zmianie w `.env` wykonaj `php current/artisan config:clear` i `simple-panel site reload`.

## Pliki PDF z przeglądarki

Pakiet taki jak Browsershot każe Chromium wydrukować stronę. W witrynie to działa i nie trzeba na nic zezwalać w sieci. Serwer potrzebuje Chromium i Node.js, które administrator instaluje raz dla wszystkich witryn:

```sh
sudo apt-get install chromium nodejs npm
```

Potem zaloguj się do witryny. Pierwszy wiersz instaluje pakiet w katalogu witryny, a nie w `current`, żeby został tam przy każdym nowym wydaniu. Chromium już jest i nie pobiera się jeszcze raz. Puppeteer 24 to ostatnia wersja, która pasuje do Node.js z Debiana 13:

```sh
PUPPETEER_SKIP_DOWNLOAD=1 npm install puppeteer@24
cd current
php ../composer.phar require --update-no-dev spatie/browsershot
cd ..
```

Jeśli używasz [wdrożeń](deployment.md), wykonaj tam tylko pierwszy wiersz, a `composer require spatie/browsershot` na swoim komputerze.

Projekt musi wskazać, gdzie jest Chromium, i uruchamiać je bez jego własnego sandboxa, bo tutaj nie może go ono utworzyć:

```php
Browsershot::url('https://example.com/invoice/1')
    ->setChromePath('/usr/bin/chromium')
    ->noSandbox()
    ->preventUnsuccessfulResponse()
    ->save(storage_path('app/invoice.pdf'));
```

- **Bez `noSandbox()`:** pojawia się błąd „No usable sandbox!”.
- **Bez `preventUnsuccessfulResponse()`:** ze strony, która pokazuje błąd, powstaje PDF z tym błędem.
- **Przeglądarka nie jest zalogowana.** Zamiast strony, którą może zobaczyć tylko klient, drukuje stronę logowania. Daj jej więc gotową stronę: `Browsershot::html(view('invoice', ['invoice' => $invoice])->render())` w miejsce pierwszego wiersza.
- **Twórz pliki PDF w kolejce.** Każdy uruchamia całą przeglądarkę, a PDF ze strony tej samej witryny potrzebuje drugiego procesu PHP, podczas gdy pierwszy czeka.
- **Drukuj tylko własne strony.** Obca strona, która włamie się do przeglądarki, dostaje wszystko, co ma witryna.
- **Teksty po chińsku, japońsku lub koreańsku:** administrator instaluje jeszcze `fonts-noto-cjk`.

## Zadania, które trwają długo

Laravel sam przerywa zadanie z kolejki po 60 sekundach, niezależnie od panelu. Dla dłuższego muszą do siebie pasować trzy liczby, każda większa od poprzedniej:

1. **Czas zadania:** `timeout` w `config/horizon.php` albo `--timeout=300` w poleceniu workera kolejki. Zadanie może mieć własny czas: `public $timeout = 300;` w swojej klasie. Ale Horizon, gdy ma się zakończyć, czeka tylko tyle, ile jest w `config/horizon.php`, a potem przerywa wszystko, co jeszcze trwa. Dlatego czas najdłuższego zadania wpisz tam w każdym przypadku.
2. **Kiedy uznaje się je za utracone:** `retry_after` w `config/queue.php` dla połączenia, którego używasz. Jeśli to mniej, niż zadanie potrzebuje, drugi worker zaczyna je, gdy pierwszy jeszcze nad nim pracuje, i wykonuje się ono dwa razy. Nowy projekt ma 90 sekund.
3. **Czas na dokończenie pracy na zakładce Programy:** 10 minut, jeśli go nie zmienisz. Jeśli jest za krótki, wdrożenie może przerwać zadanie.

## Nowa wersja projektu

Zaloguj się przez SSH. Jeśli projekt pochodzi z git, te polecenia pobierają najnowszą wersję. Przez cały ten czas odwiedzający widzą stronę, która o tym mówi. Skopiuj wszystko naraz, z nawiasami i `set -e`, które zatrzymują całość przy pierwszym błędzie:

```sh
(
set -e
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
php artisan up
simple-panel site reload
)
```

Jeśli nie uda się któryś z wierszy po `php artisan down`, na przykład migracja, odwiedzający dalej widzą tę stronę, bo projekt może wtedy nie pasować do swojej bazy danych. Ostatni komunikat mówi dlaczego. Napraw to i wykonaj wszystko jeszcze raz albo [przywróć pliki i bazy danych](backups.md#restoring-a-site) z kopii zapasowej. Jeśli nic się jeszcze nie zmieniło, `php current/artisan up` znowu wpuszcza odwiedzających.

`simple-panel site reload` uruchamia ponownie workera kolejki albo Horizon, gdy dokończy on bieżące zadanie, bo ma jeszcze stary kod. Jak aktualizować bez przerwy dla odwiedzających, mówi strona [Wdrożenia](deployment.md#if-the-site-is-in-use-already).

Jeśli migracje zmieniają coś, czego potrzebuje jeszcze trwające zadanie, zatrzymaj wcześniej kolejkę: potrzebne wiersze, z Deployerem i bez niego, są w części [Wdrożenie, które musi zatrzymać kolejkę](deployment.md#a-deployment-that-has-to-stop-the-queue).

## Inna nazwa witryny

Gdy [zmienisz nazwę witryny](sites.md#another-name-for-a-site), zmień adres w wierszu `APP_URL` w pliku `.env` projektu. Z niego biorą się linki w mailach i te, które tworzą zadania. Potem zaloguj się przez SSH i wpisz:

```sh
php current/artisan config:clear
simple-panel site reload
```

## Gdy coś nie działa

- **500 albo pusta strona.** Zajrzyj do `storage/logs/laravel.log` w projekcie i na zakładkę **Logi**.
- **404 albo 403 od nginx.** Katalog publiczny witryny jest pusty albo projekt jest w innym. Który to jest, mówi zakładka **Przegląd**.
- **„Connection refused” albo „Could not connect to server” z adresem tego serwera albo sieci prywatnej.** Nowa witryna nie ma tam dostępu do innych usług. Zakładka **Sieć** wymienia takie połączenie w części **Ostatnio odrzucone** i tam możesz na nie zezwolić, zobacz [Gdy coś jest odrzucane](sites.md#if-something-is-refused). O serwerze poczty na tym serwerze mówi część [Maile](#mails). Bazy z zakładki **Bazy danych**, Redis z zakładki **Redis** i wszystko w internecie nie wymagają niczego. O bazie danych, którą instalujesz bez pomocy panelu, mówi część [Inne bazy danych](databases.md#other-databases).
- **Nikt nie dostaje maili, a błędu nie ma.** Zobacz [Maile](#mails).
- **Przesyłany plik jest za duży.** Limit to **Największy przesyłany plik (MB)** na zakładce **PHP**.
- **Polecenie mówi, że brakuje rozszerzenia PHP, albo „could not find driver”.** Zobacz [Rozszerzenia](php.md#extensions). Dla PostgreSQL jest to **pgsql**.
- **Ustawienie w `.env` nie działa.** Wykonaj `php current/artisan config:clear`.
- **Zadania czekają w kolejce i nikt ich nie wykonuje.** Zajrzyj na zakładkę **Programy**: worker kolejki albo Horizon musi tam mieć stan „Działa”. „Wstrzymany” oznacza, że wdrożenie go zatrzymało i nie uruchomiło znowu. Robi to `simple-panel program start` z jego nazwą. Jeśli kolejka jest w Redisie, worker innego połączenia nie widzi jej zadań, więc po każdej zmianie w `.env` wykonaj `simple-panel site reload`.
- **`/horizon` pokazuje 403.** Zobacz [Horizon](#horizon): nikt nie dostał jeszcze pozwolenia, żeby tę stronę otworzyć.
- **`/horizon` mówi, że Horizon jest nieaktywny.** Jego program nie działa albo jest wstrzymany, albo używa innego Redisa niż witryna. Wykonaj `php current/artisan config:cache` i `simple-panel site reload`.
- **Błąd, który wspomina o Redisie.** Zobacz [Gdy coś nie działa](redis.md#if-something-does-not-work).
