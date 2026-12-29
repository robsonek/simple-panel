# Wdrożenia

Wdrożenie przenosi nową wersję Twojego projektu na serwer. Ta strona pokazuje, jak to robić jednym poleceniem i bez przerwy dla odwiedzających. Używa do tego [Deployera](https://deployer.org), darmowego programu, który działa na Twoim komputerze i nadaje się do każdego projektu PHP. [Pełny przykład dla Laravela](#a-complete-example-for-laravel) jest na końcu. W miejsce `example.com` wpisz swoją domenę.

Deployer umieszcza każdą wersję, zwaną wydaniem, w osobnym katalogu. `current` to link do tego, które widzą odwiedzający:

```text
/var/www/example.com/
    current -> releases/2
    releases/1
    releases/2
    shared/
```

To, co ma przetrwać wdrożenie, na przykład ustawienia i przesłane pliki, jest w `shared`. Jeśli wdrożenie nie uda się w połowie, odwiedzający dalej widzą poprzednie wydanie.

## Przygotowanie witryny

1. **Witryna.** [Dodaj ją](sites.md#adding-a-site) i wybierz jej rodzaj. Dla Laravela zostaw katalog publiczny `current/public`. Dla innego projektu wpisz `current`, a za nim katalog, który mają widzieć odwiedzający, na przykład `current/public` albo `current/web`. Jeśli witryna już istnieje, zmień to na zakładce **Ustawienia**.

2. **Twój klucz.** Na zakładce **SSH** dodaj swój publiczny klucz SSH i zaloguj się raz poleceniem, które strona potem pokaże. Wszystkie polecenia z następnych kroków są dla tej sesji.

3. **Klucz do repozytorium.** Serwer sam pobiera kod z prywatnego repozytorium i potrzebuje do tego klucza. Utwórz go, przy każdym pytaniu naciśnij Enter, i wyświetl jego publiczną część:

   ```sh
   ssh-keygen -t ed25519
   cat ~/.ssh/id_ed25519.pub
   ```

   Dodaj ten wiersz w repozytorium jako klucz wdrożeniowy (deploy key) tylko do odczytu. Na GitHubie robi się to w „Settings”, „Deploy keys”, bez zaznaczania „Allow write access”. Kto włamie się do witryny, może nim czytać repozytorium, więc utwórz osobny klucz dla każdej witryny i nigdy nie używaj własnego.

   Sprawdź potem, czy to działa, z adresem swojego repozytorium. Za pierwszym razem pojawi się pytanie, czy ufasz serwerowi repozytorium:

   ```sh
   git ls-remote git@github.com:you/shop.git
   ```

   „Connection refused” przy serwerze git na tym serwerze albo w sieci prywatnej oznacza, że witryna nie ma do niego jeszcze dostępu. Przez HTTPS jest to „Could not connect to server”. Na zakładce **Sieć** zezwól na port 22 tego serwera albo na adres serwera git z portem 22, a dla HTTPS na port 443, patrz [Z czym łączy się witryna](sites.md#what-a-site-reaches).

4. **Ustawienia projektu.** Umieść je w `shared` przed pierwszym wdrożeniem. O projekcie innym niż Laravel mówi część [niżej](#for-another-project). Dla Laravela jest to plik `.env`. Bez niego Deployer bierze `.env.example`, w którym włączony jest tryb debugowania, a każdy błąd pokazuje odwiedzającym fragmenty Twojego kodu i ustawień:

   ```sh
   mkdir -p shared
   nano shared/.env
   ```

   Nowemu projektowi z bazą danych z zakładki **Bazy danych** wystarczy to poniżej. Na końcu trzech ostatnich wierszy wpisz nazwę bazy, jej użytkownika i jego hasło. Wartość dla `APP_KEY` wypisze na Twoim komputerze `php artisan key:generate --show`:

   ```ini
   APP_NAME=Shop
   APP_ENV=production
   APP_KEY=base64:...
   APP_DEBUG=false
   APP_URL=https://example.com

   DB_CONNECTION=mariadb
   DB_HOST=localhost
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Użyj MariaDB, a nie SQLite: baza danych w katalogu wydania zostaje w nim, gdy pojawia się następne. Jeśli witryna ma [Redisa](laravel.md#a-cache-a-queue-and-sessions-in-redis), jego wiersze też należą do tego pliku, a Redis działa dalej przy każdym wydaniu. Tak samo [programy](programs.md) witryny, na przykład Horizon albo worker kolejki, które po każdym wdrożeniu uruchamiają się ponownie z nowym kodem.

### Jeśli witryna jest już używana

Deployer zatrzymuje się, jeśli `current` jest katalogiem. Zrób z niego link i zachowaj ustawienia oraz przesłane pliki. Te wiersze są dla Laravela, a odwiedzający niczego nie zauważą:

```sh
mkdir -p shared &&
cp current/.env shared/.env &&
cp -a current/storage shared/storage &&
ln -s previous previous && mv --exchange -T previous current
```

Jeśli któryś z nich się nie uda, następne się nie wykonają i dla odwiedzających nic się nie zmieni. Ostatni wiersz tworzy link i w jednym kroku zamienia go miejscami z katalogiem, więc `current` istnieje przez cały czas. Pliki przesłane między trzecim wierszem a pierwszym wdrożeniem są tylko w `previous/storage`. Usuń `previous`, gdy nowe wydania już działają.

## Przygotowanie projektu

1. Dodaj Deployera do projektu na swoim komputerze:

   ```sh
   composer require --dev deployer/deployer
   ```

2. Umieść plik `deploy.php` obok `composer.json`. Weź [przykład](#a-complete-example-for-laravel) i zmień w nim cztery rzeczy: adres repozytorium, serwer, użytkownika i ścieżkę. Serwer i użytkownik są w poleceniu na zakładce **SSH**: użytkownik przed `@`, a serwer za nim.

3. Sam z siebie serwer nie ma Node.js, więc przykład buduje pliki dla przeglądarki na Twoim komputerze i wysyła je na serwer. Potrzebne są do tego na Twoim komputerze `npm` i `rsync`, a w projekcie plik `package-lock.json`, który tworzy `npm install`. Jeśli projekt nie ma takich plików dla przeglądarki, usuń zadanie `build` i wiersz z `after` pod nim.

4. Zatwierdź to wszystko w git i wypchnij do repozytorium.

## Wdrażanie

Najpierw wypchnij swoje zmiany, bo serwer bierze kod z repozytorium. Potem wykonaj to w katalogu projektu:

```sh
vendor/bin/dep deploy
```

Pliki dla przeglądarki pochodzą z Twojego komputera, więc miej na nim tę samą wersję. Jeśli zmiana jest ryzykowna dla bazy danych, wybierz przedtem **Zrób kopię teraz** na zakładce **Kopie zapasowe** witryny.

### Cofanie

To polecenie w kilka sekund przywraca wydanie sprzed obecnego:

```sh
vendor/bin/dep rollback
```

`vendor/bin/dep releases` pokazuje listę wydań. Tak wracasz do wybranego, tutaj do trzeciego:

```sh
vendor/bin/dep rollback -o rollback_candidate=3
```

Cofnięcie wydania nie cofa tego, co wdrożenie zmieniło w bazie danych. Jeśli stary kod nie może z tym działać, [przywróć też bazy danych](backups.md#restoring-a-site) z kopii zapasowej. Przepada wtedy to, co odwiedzający zrobili od utworzenia tej kopii.

## Dlaczego przeładowanie jest na końcu

`simple-panel site reload` to polecenie, które może wykonać użytkownik każdej witryny z PHP. PHP tej witryny zaczyna wtedy od nowa, a polecenie wypisuje `PHP of this site has been reloaded.` Jeśli witryna ma [programy](programs.md), uruchamia je też ponownie i wymienia w drugim wierszu: `Programs that start again with the new files, each once it has finished what it is doing: queue.` Przykład wykonuje je po każdym wdrożeniu i każdym cofnięciu. Możesz je też wykonać w sesji SSH albo w zadaniu crona.

PHP trzyma kod każdego pliku w pamięci. Każde wydanie ma nowe pliki, a te z wcześniejszych zostają w niej, dopóki PHP nie zostanie przeładowane. Po wielu wdrożeniach pamięć jest pełna i witryna zwalnia bez żadnego komunikatu. Odwiedzający widzą nowe wydanie także bez `simple-panel site reload`, ale wtedy każde wdrożenie przybliża ten moment.

- **Żądania, na które PHP właśnie odpowiada, mają najwyżej 10 sekund na zakończenie.** Nowe czekają do tego czasu. To, co trwa dłużej, zostaje przerwane.
- **Te żądania używają jeszcze poprzedniego wydania.** Zachowuj więc co najmniej dwa wydania. Przykład zachowuje pięć.
- **Witryna z dużym ruchem może na niektóre żądania odpowiedzieć błędem.** Czekać może 128 żądań. Przy ponad około 13 na sekundę do PHP to nie wystarczy, jeśli akurat wtedy jedno żądanie potrzebuje pełnych 10 sekund.
- **Jeśli ktoś ręcznie zmienił konfigurację PHP tej witryny,** trwające żądania mogą zostać przerwane od razu. Czy tak jest, mówi zakładka **Przegląd**, a **Zastosuj ponownie ustawienia** to kończy. Ręczne zmiany wtedy przepadają i nie zostaje żadna ich kopia.
- **Programy najpierw kończą swoje zadanie.** Wdrożenie na to nie czeka. Worker, który pracuje nad dziesięciominutowym zadaniem, kończy je z poprzednim wydaniem, a potem uruchamia się ponownie z najnowszym, także po trzech wdrożeniach w tym czasie. Jeśli Twoje zadania trwają tak długo, zachowuj dość wydań, żeby nie zniknęło to, którego worker jeszcze używa.
- **Niektóre programy mogą działać dalej.** Program, który nie ma zaznaczonego **Uruchamiaj ponownie, gdy pojawi się nowy kod**, [nie ma nic wspólnego z projektem](programs.md#a-program-that-deployments-leave-alone) i `simple-panel site reload` go nie rusza. Program [wstrzymany](#a-deployment-that-has-to-stop-the-queue) pozostaje wstrzymany, a `simple-panel site reload` wymienia go w osobnym wierszu.
- **Dotyczy to tylko PHP i programów.** Polecenie nie czyści pamięci podręcznej projektu i nie kończy zadań crona.

Bez Deployera, na przykład gdy zastępujesz pliki przez `git pull` albo SFTP, nie potrzebujesz tego: PHP zauważa zmieniony plik w ciągu kilku sekund. Jeśli wydania tworzy inne narzędzie, niech robi na końcu to samo co Deployer:

```sh
ln -s releases/2 next && mv -T next current && simple-panel site reload
```

## Pełny przykład dla Laravela

```php
<?php

namespace Deployer;

require 'recipe/laravel.php';

// With PHP 8.6 on this computer, Deployer 8.0.5 would stop at the upload without this line.
error_reporting(E_ALL & ~E_DEPRECATED);

set('repository', 'git@github.com:you/shop.git');

host('example.com')
    ->set('remote_user', 'sp_example_com_0123ab')
    ->set('deploy_path', '/var/www/example.com');

// How many releases stay on the server. Never fewer than 2.
set('keep_releases', 5);

// PHP runs as the user of the site, so nobody else has to write there.
set('writable_mode', 'chmod');

desc('Builds the files for the browser on this computer, and uploads them');
task('build', function () {
    runLocally('npm ci');
    runLocally('npm run build');
    upload('public/build/', '{{release_path}}/public/build/');
});
after('deploy:update_code', 'build');

// Laravel would also end Horizon, but cannot reach it from here. simple-panel site reload restarts it.
task('artisan:reload', artisan('reload --except=horizon:terminate', ['min' => '12.41']));

desc('Reloads the PHP of the site, and restarts its programs');
task('site:reload', function () {
    run('simple-panel site reload');
});
after('deploy', 'site:reload');
after('rollback', 'site:reload');

// A deployment that has failed is not in the way of the next one, and a rollback leaves its release out.
desc('Marks the release of a deployment that has failed');
task('deploy:mark_failed', function () {
    run('cd {{deploy_path}} && if [ -h release ]; then touch release/BAD_RELEASE; fi');
});
after('deploy:failed', 'deploy:mark_failed');
after('deploy:failed', 'deploy:unlock');
```

Po pierwszym wdrożeniu dodaj zadanie crona dla schedulera i program dla kolejki, patrz [dwa ostatnie kroki dla Laravela](laravel.md#from-an-empty-site-to-laravel), albo [Horizon](laravel.md#horizon).

Jeśli masz `deploy.php` z wcześniejszej wersji tej strony, zmień jego ostatni krok: polecenie `site-reload` nazywa się teraz `simple-panel site reload`, a dawnego już nie ma. Mogą w nim też być dwa wiersze z `artisan:queue:restart`. Są potrzebne tylko dopóty, dopóki [kolejkę obsługuje zadanie crona](laravel.md#if-a-cron-job-does-the-queue-so-far), a poza tym nie szkodzą.

### Wdrożenie, które musi zatrzymać kolejkę

Potrzebujesz tego tylko wtedy, gdy migracja zmienia bazę danych tak, że poprzedni kod nie może z nią działać, na przykład zmienia nazwę kolumny. Bez tego zadanie z kolejki, które trwa podczas migracji, może się nie udać albo zapisać coś błędnie, bo jego kod pochodzi z poprzedniego wydania. Nowy kod trafia do kolejki dopiero na końcu, a samo `php artisan down` nie czeka na zadanie, które już się zaczęło.

Dodaj to do `deploy.php`. Jeśli Twój program nie nazywa się na zakładce **Programy** `queue`, na przykład dlatego, że to Horizon, zmień pierwszy wiersz:

```php
set('queue_program', 'queue');
set('pause', false);

desc('Has the queue finish its present job and stop, and shows visitors that the site is being changed');
task('site:pause', function () {
    if (get('pause')) {
        // The present job may take an hour. Deployer would give up after five minutes.
        run('simple-panel program stop {{queue_program}}', timeout: 3600);
        invoke('artisan:down');
    }
});
before('artisan:migrate', 'site:pause');

desc('Starts the queue again, and lets visitors in');
task('site:resume', function () {
    // After an ordinary deployment there is nothing to start, and this does nothing.
    run('simple-panel program start --if-paused {{queue_program}}');
    invoke('artisan:up');
});
after('site:reload', 'site:resume');
```

Dla zwykłego wdrożenia nic się nie zmienia. Wdrożenie z taką migracją uruchamiasz tak:

```sh
vendor/bin/dep deploy -o pause=yes
```

Dzieje się wtedy po kolei: kolejka kończy bieżące zadanie i zatrzymuje się, odwiedzający dostają stronę z napisem „Service Unavailable”, wykonują się migracje, nowe wydanie zajmuje miejsce starego, kolejka uruchamia się z nowym kodem, a odwiedzający znowu są wpuszczani. Nowe zadania czekają w tym czasie w kolejce i żadne nie przepada.

**Jeśli wdrożenie nie uda się po drodze, kolejka pozostaje wstrzymana, a strona zostaje,** bo nie wiadomo, czy poprzedni kod może działać z bazą danych w takim stanie. O wstrzymanym programie mówią zakładka **Programy** i pulpit. Wybierz jedno z dwojga:

- **Napraw błąd i wdróż jeszcze raz,** z `-o pause=yes` albo bez. Na końcu wszystko znowu działa.
- **Wróć do tego, co było.** [Przywróć bazy danych](backups.md#restoring-a-site), jeśli migracja już coś zmieniła. Potem to polecenie znowu uruchamia kolejkę i wpuszcza odwiedzających, z poprzednim wydaniem:

  ```sh
  vendor/bin/dep site:resume
  ```

Bez Deployera są to wiersze dla sesji na serwerze, tutaj dla projektu, którego pliki zastępujesz na miejscu. Przedtem wybierz **Zrób kopię teraz** na zakładce **Kopie zapasowe** witryny. Skopiuj wszystko naraz, z nawiasami i `set -e`: dzięki nim wszystko zatrzymuje się przy pierwszym błędzie. Inaczej po nieudanej migracji wróciliby odwiedzający i ruszyłyby zadania z kolejki.

```sh
(
set -e
simple-panel program stop queue
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
simple-panel site reload
simple-panel program start queue
php artisan up
)
```

Jeśli któryś z wierszy się nie uda, następne się nie wykonają, a ostatni komunikat mówi dlaczego. Jeśli jest to wiersz po `php artisan down`, kolejka pozostaje wstrzymana, a odwiedzający dalej widzą stronę z komunikatem. Jeśli wcześniejszy, odwiedzający niczego nie zauważą, ale kolejka może już być wstrzymana. Wybierz wtedy jedno z dwojga:

- **Napraw błąd i wykonaj wszystko jeszcze raz.** To, co jest już wstrzymane albo zamknięte, nie powoduje błędu.
- **Wróć do tego, co było.** [Przywróć pliki i bazy danych](backups.md#restoring-a-site) z kopii zapasowej, żeby jedno pasowało do drugiego. Kolejka pozostaje wtedy wstrzymana, więc uruchom ją przez `simple-panel program start queue`. Jeśli odwiedzający nadal widzą stronę z komunikatem, wykonaj `php current/artisan up`.

### Dla innego projektu

Zastąp `recipe/laravel.php` przez `recipe/composer.php` albo przez `recipe/common.php`, jeśli serwer nie musi niczego instalować Composerem. Usuń wiersz z `artisan` i ten nad nim, a także `build`, jeśli go nie potrzebujesz. Potem podaj pliki i katalogi, które mają przetrwać wdrożenie, na przykład:

```php
set('shared_files', ['config.php']);
set('shared_dirs', ['public/uploads']);
```

Są w `shared` pod tymi samymi nazwami. Umieść tam pliki przed pierwszym wdrożeniem, tutaj `shared/config.php`.

## Gdy wdrożenie nie działa

Wdrożenie, które zatrzymało się przed końcem, nic nie zmieniło dla odwiedzających, może z wyjątkiem bazy danych. `vendor/bin/dep deploy -v` pokazuje każde polecenie i to, co ono wypisuje.

- **„Deploy locked by”:** trwa inne wdrożenie albo jakieś zostało przerwane, na przykład dlatego, że Twój komputer stracił połączenie. Jeśli masz pewność, że żadne nie trwa, `vendor/bin/dep deploy:unlock` usuwa blokadę.
- **„There is a directory (not symlink) at”:** patrz [Jeśli witryna jest już używana](#if-the-site-is-in-use-already).
- **„Can't detect http user name”:** w `deploy.php` brakuje wiersza z `writable_mode`.
- **„Permission denied (publickey)”:** jeśli mówi to `git`, repozytorium nie zna klucza witryny. Wypróbuj polecenie z `git ls-remote` powyżej. W przeciwnym razie na zakładce **SSH** nie ma Twojego własnego klucza.
- **Ostrzeżenie o `unzip`:** nie szkodzi.
- **Nie udało się tylko `site:reload`:** nowe wydanie już jest. Komunikat mówi dlaczego, a `vendor/bin/dep site:reload` próbuje jeszcze raz.
- **Zmiana w `shared/.env` nie działa:** wdrożenie trzyma w wydaniu kopię ustawień. Wykonaj `php current/artisan config:cache`.
- **Błąd, który wspomina o Redisie, odkąd go masz:** wiersze z zakładki **Redis** należą do `shared/.env`, a ten do `config/database.php` do projektu, który potem wdrażasz.
- **Kolejka nadal robi to, co stary kod:** jej worker ma długie zadanie albo wdrożenie nie doszło do `site:reload`. Które z dwojga, mówi zakładka **Programy**.
- **Odwiedzający widzą „Service Unavailable” albo kolejka ma stan „Wstrzymany”:** nie udało się wdrożenie ze wstrzymaniem. Patrz [Wdrożenie, które musi zatrzymać kolejkę](#a-deployment-that-has-to-stop-the-queue).
- **`simple-panel program stop` mówi, że program został uruchomiony przed aktualizacją panelu:** wykonaj raz `simple-panel site reload` w sesji SSH i wdróż jeszcze raz.
- **`site-reload: command not found`:** polecenie nazywa się teraz `simple-panel site reload`. Zmień je w `deploy.php`. Nowe wydanie już jest, więc wykonaj nowe polecenie raz w sesji SSH.
- **Odwiedzający widzą błąd od czasu wdrożenia:** wróć przez `vendor/bin/dep rollback` i zajrzyj na zakładkę **Logi**.
