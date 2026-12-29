# PHP bez Sury

PHP wszystkich witryn pochodzi z [packages.sury.org](https://packages.sury.org/php/), bo tam jest kilka wersji obok siebie. Sam Debian 13 ma tylko PHP 8.4, które dostaje aktualizacje bezpieczeństwa od Debiana. Ta strona opisuje, jak na nie przejść, jeśli Sury przestanie działać na dobre.

**Tą drogą może pójść tylko witryna, która działa z PHP 8.4.** Nowy serwer i nowa witryna zaczynają od PHP 8.5, którego Debian 13 nie ma, więc taka witryna musi najpierw wrócić do 8.4, a jej kod musi z nim działać. Jeśli to wyjście awaryjne jest dla którejś witryny ważne, wybierz dla niej 8.4 już teraz, gdy wszystko działa: zainstaluj 8.4 na stronie **PHP**, jeśli go tam nie ma, i wybierz je przy dodawaniu witryny albo na zakładce **Ustawienia**. Twórcy PHP wspierają 8.4 do końca 2028 roku, a Debian dba o swój pakiet tak długo, jak wspiera Debiana 13.

**Przede wszystkim: nic się nie psuje, jeśli z Sury nie można się połączyć.** Zainstalowane PHP działa dalej. Nie dostaje tylko aktualizacji i nie można zainstalować innej wersji. Mówi o tym strona **Serwer**. Zanim zrobisz cokolwiek z tego, co jest niżej, poczekaj kilka dni.

## Co trzeba wiedzieć wcześniej

- Potem zostaje tylko PHP 8.4. Witryna z późniejszą wersją, na przykład 8.5 jak nowe witryny, musi do niego wrócić, a witrynę z wcześniejszą trzeba do niego przygotować. Witrynę, która nie może działać z 8.4, trzeba przenieść na inny serwer.
- Debian ma te same pakiety, które panel instaluje z Sury, z tymi samymi rozszerzeniami. Jeśli na stronie **PHP** albo na serwerze dodano więcej rozszerzeń, zobacz krok 4.
- **Nie uruchamiaj potem `sudo simple-panel setup`**, dopóki jakaś wersja panelu nie przestanie potrzebować Sury: instalator znów dodaje źródło Sury i kończy się błędem, jeśli ono nie odpowiada. Aktualizacje panelu, kopie zapasowe i wszystko na jego stronach działa bez tego, oprócz instalowania wersji PHP i ich rozszerzeń.
- Od tej pory pulpit ostrzega, że repozytorium PHP zostało zmienione, i zaleca właśnie uruchomienie instalatora. Nie rób tego: ostrzeżenie jest słuszne, ale ta zmiana jest celowa.
- Przywracanie witryny, która nadal istnieje, zachowuje jej obecną wersję. Witryny, której już nie ma, a która w chwili tworzenia kopii używała innej wersji niż 8.4, nie da się przywrócić: przywracanie chce zainstalować tamtą wersję z Sury i się nie udaje. Zamiast tego utwórz witrynę z PHP 8.4, a pliki i bazy danych weź z kopii, zobacz [Odczytywanie kopii bez panelu](recovery.md#reading-a-backup-without-the-panel).

## Zmiana

1. Zrób kopię zapasową: `sudo simple-panel backup run`

2. W panelu wybierz PHP 8.4 dla każdej witryny na zakładce **Ustawienia** i obejrzyj każdą z nich. Strona **PHP** pokazuje, które witryny używają których wersji. Jeśli nie ma na niej 8.4, zainstaluj je teraz, dopóki Sury jeszcze działa; jeśli już nie działa, zobacz [niżej](#if-php-84-is-not-installed). Potem usuń na stronie **PHP** wszystkie inne wersje.

3. Wyłącz źródło Sury i upewnij się, że pozostałe działają:

   ```sh
   sudo mv /etc/apt/sources.list.d/simple-panel-sury.sources /root/
   sudo apt update
   ```

4. Sprawdź, co jest zainstalowane z Sury. Dla każdego z tych pakietów `apt-cache madison NAME`, z jego nazwą zamiast `NAME`, musi pokazywać wersję z Debiana. Jeśli nie pokazuje żadnej, usuń ten pakiet poleceniem `sudo apt remove NAME`:

   ```sh
   sury=$(dpkg-query -W -f '${db:Status-Status} ${Package} ${Version}\n' | awk '$1 == "installed" && /debsuryorg/ {print $2}')
   echo $sury
   ```

5. W tym samym terminalu zainstaluj w ich miejsce pakiety z Debiana. Mają niższe wersje, na co apt zgadza się tylko po pierwszym poleceniu:

   ```sh
   printf 'Package: %s\nPin: release o=Debian\nPin-Priority: 1001\n' "$(echo $sury)" | sudo tee /etc/apt/preferences.d/php-from-debian.pref
   sudo apt install --allow-downgrades $sury
   sudo rm /etc/apt/preferences.d/php-from-debian.pref
   ```

   Zanim potwierdzisz, przeczytaj listę: nie może niczego usuwać. Jeśli apt pyta o plik w `/etc/php`, zachowaj swoją wersję tylko wtedy, gdy ten plik jest zmieniony przez Ciebie.

6. Sprawdź wynik. Pierwsze polecenie nie może nic wypisać, a drugie musi wypisać wersję z `deb13`:

   ```sh
   dpkg-query -W -f '${db:Status-Status} ${Package} ${Version}\n' | grep '^installed.*debsuryorg'
   dpkg-query -W php8.4-fpm
   ```

   Panel sam uruchamia ponownie PHP witryn w ciągu kilku minut. Potem obejrzyj każdą witrynę.

Jeśli coś pójdzie nie tak, przywróć źródło poleceniem `sudo mv /root/simple-panel-sury.sources /etc/apt/sources.list.d/` i wykonaj `sudo apt update && sudo apt full-upgrade`. Dopóki Sury odpowiada, jego pakiety wtedy wracają.

## Jeśli PHP 8.4 nie jest zainstalowane

Tak jest na każdym serwerze zainstalowanym z wersją 0.1.1 lub późniejszą, chyba że ktoś zainstalował je na stronie **PHP**. Bez Sury panel nie może go zainstalować, ale używa takiego, które zainstalujesz samodzielnie. Działa ono obok wersji, które są jeszcze z Sury, więc witryny możesz zmieniać jedna po drugiej. Najpierw wykonaj krok 3. Pierwsze polecenie sprawia, że nie uruchamia się usługa z pakietu, bo każda witryna ma własną:

```sh
sudo systemctl mask php8.4-fpm.service
sudo apt install php8.4-fpm php8.4-cli php8.4-mbstring php8.4-xml php8.4-bcmath php8.4-curl php8.4-intl php8.4-zip php8.4-gd php8.4-redis php8.4-mysql php8.4-sqlite3
```

Potem przejdź do kroku 2. Kroki 4 i 5 są nadal potrzebne dla kilku pakietów wspólnych dla wszystkich wersji, takich jak `php-common`.
