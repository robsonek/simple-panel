# PHP

Obok siebie może być zainstalowanych kilka wersji PHP, a każda witryna używa jednej z nich.

## Zmiana wersji witryny

1. Otwórz stronę **PHP**. Jeśli wersja jest w części **Dostępne**, wybierz **Zainstaluj** obok niej. Na początku nie ma ona rozszerzeń dodanych do innej wersji, więc dodaj je teraz, zobacz [Rozszerzenia](#extensions).
2. Otwórz witrynę i przejdź do zakładki **Ustawienia**. Wybierz wersję w polu **Wersja PHP**, a potem **Zapisz i zastosuj**. Następna strona mówi, że PHP witryny uruchomi się ponownie, i nie wymaga kodu.
3. Obejrzyj witrynę. Jeśli nie działa, wybierz z powrotem poprzednią wersję.

Strona **PHP** i zakładka **PHP** witryny mówią, do kiedy twórcy PHP wspierają wersję, tak jak [php.net](https://www.php.net/supported-versions.php). Potem jest to **Koniec wsparcia (End of life)**. Wybierz najnowszą wersję, którą obsługuje Twoja aplikacja. Panel ostrzega przed witryną, której wersja jest już po końcu wsparcia.

Pakiety takiej wersji mogą być mimo to nowe: ich opiekun, [packages.sury.org](https://packages.sury.org/php/), przenosi do nich poprawki bezpieczeństwa z nowszych wersji, ale niczego nie obiecuje. Strona **PHP** mówi, z którego dnia jest pakiet każdej wersji, jeśli to wiadomo. To dzień, w którym pakiet zbudowano, a nowy dzień nie musi oznaczać nowej poprawki. Zmień więc wersję na nowszą, gdy tylko witryna na to pozwoli, ale nie spiesz się z powodu samej daty.

Zadania crona, programy i sesje SSH też używają wersji tej witryny.

**Usuń** usuwa wersję z serwera. Ten przycisk jest tylko wtedy, gdy wersji nie używa żadna witryna. Napis "Koniec wsparcia (End of life)" z dniem przy wersji mówi, że twórcy PHP już jej nie wspierają, a **Wkrótce koniec wsparcia**, że będą to robić krócej niż trzy miesiące. Wersje po końcu wsparcia, których nikt nie używa, są zwinięte na końcu listy **Dostępne**.

To, co trzeba zrobić, jest na górze strony: **Napraw**, jeśli pakietów wersji brakuje albo są zainstalowane tylko częściowo, i **Zainstaluj**, jeśli witryna ma używać wersji, której serwer nie ma, na przykład dlatego, że ktoś ją tam usunął. Bez niej PHP takiej witryny nie może się uruchomić.

## Limity witryny

Zakładka **PHP** witryny ma te limity:

| Limit | Nowa witryna | Możliwe | Co oznacza |
|---|---|---|---|
| **Limit pamięci (MB)** | 256 | od 64 do 4096 | Ile pamięci może najwyżej zająć jedno żądanie. |
| **Największy przesyłany plik (MB)** | 64 | od 1 do 2048 | Jak duży plik może najwyżej przesłać odwiedzający. |
| **Czas wykonywania (sekundy)** | 60 | od 10 do 3600 | Jak długo może działać skrypt, zanim PHP go zatrzyma. |
| **Zmienne wejściowe** | 3000 | od 1000 do 100000 | Ile pól formularza PHP najwyżej odczyta z jednego żądania. |
| **Procesy** | 5 | od 1 do 200 | Ile żądań PHP obsługuje jednocześnie, pozostałe czekają. |

- **„Allowed memory size exhausted” w logu:** zwiększ **Limit pamięci (MB)**.
- **Witryna jest wolna, gdy odwiedza ją wiele osób:** zwiększ **Procesy**. PHP, zadania crona, [programy](programs.md) i [Redis](redis.md) witryny mogą razem zająć 75% pamięci serwera, a panel ostrzega, jeśli same procesy PHP mogą zająć więcej.

**Na serwerze**, na górze zakładki, mówi, czy to właśnie obowiązuje. Jeśli pasuje kilka naraz, najgorszy jest na początku:

- **Ustawienia obowiązują:** PHP witryny działa z tym, co jest zapisane.
- **Ustawienia jeszcze nie obowiązują:** operacja, która wprowadza zmianę na serwer, jeszcze się nie zakończyła. Jeśli do tego czasu serwer ma inne wartości, zakładka je wymienia.
- **Obowiązują inne ustawienia:** serwer ma inną wersję albo inne limity, a zakładka je wymienia. Dzieje się tak na przykład po przywróceniu na serwerze. Ustawienia z panelu można ponownie zastosować na zakładce Przegląd tej witryny.
- **Nie działa:** witryna pokazuje tylko błędy. Jej PHP można uruchomić na stronie **Serwer**.
- **Nie ma pewności:** ostatnia operacja się nie udała, ktoś zmienił coś w tej witrynie na serwerze albo witryna wymaga Twojej uwagi. Co to jest, mówi zakładka Przegląd.

Po zmianie limitów żądania, na które PHP właśnie odpowiada, mają do 10 sekund na dokończenie, a nowe przez ten czas czekają. To, co trwa dłużej, jest przerywane, więc zmieniaj limity o spokojnej porze.

## Rozszerzenia

Każda wersja ma to, czego potrzebują WordPress i Laravel. Na stronie **PHP** wiersz pod wersją mówi, ile ma ona rozszerzeń i które z nich zostały dodane. Można go rozwinąć: najpierw jest to, co jest zainstalowane, razem z tym, co jest dołączone do każdej wersji, a potem to, co można dodać, z opisem, do czego służy. Wybierz **Dodaj** obok rozszerzenia. Dostaną je wszystkie witryny z tą wersją, także w swoich zadaniach crona, programach i sesjach SSH, a ich PHP uruchomi się w tym celu ponownie. Tego, co PHP ma zawsze, na przykład JSON, OpenSSL i PDO, nie ma na liście. Wersja zainstalowana później nie ma na początku tego, co zostało dodane do innej.

Zastanów się dwa razy nad imagick, jeśli witryna przyjmuje pliki od odwiedzających: czyta setki formatów, a luki bezpieczeństwa znajduje się w nim raz po raz. Gorzej jest, jeśli na serwerze jest Ghostscript, bo ImageMagick uruchamia go dla plików PDF. Wiersz ma pomarańczową kropkę, jeśli wersja ma imagick, a na serwerze jest Ghostscript albo nie wiadomo, czy jest.

Jeśli strona mówi, że nie wszystkie witryny używają już rozszerzeń swojej wersji, uruchom ponownie PHP tych, które wymienia, na stronie **Serwer** w części **Usługi**.

Inne rozszerzenia można zainstalować tylko na serwerze. To polecenie pokazuje wszystkie, które są dla PHP 8.5:

```sh
apt-cache search --names-only '^php8.5-'
```

A to instaluje dla niego YAML:

```sh
sudo apt install php8.5-yaml
```

Potem uruchom ponownie PHP witryn, które go potrzebują, na stronie **Serwer** w części **Usługi**. Takie rozszerzenie aktualizuje się razem z PHP.

## Maile

Panel nie ma serwera poczty. Niech każda witryna wysyła maile przez SMTP, przez serwer Twojego dostawcy poczty: WordPress potrzebuje do tego wtyczki, a Laravel ustawień `MAIL_...` w swoim pliku `.env`.

Funkcja `mail()` w PHP, której wiele aplikacji używa, jeśli nie ustawiono nic innego, potrzebuje programu na serwerze. W witrynie od razu kończy się błędem, jeśli takiego programu nie ma albo jeśli jest zainstalowany Postfix lub inny serwer poczty, który przyjmuje maile tylko od programów z większymi uprawnieniami, niż może mieć witryna. W [logu PHP](logs.md) jest wtedy „mail() has sent nothing” z powodem, także jeśli wywołało ją zadanie crona, [program](programs.md) albo sesja SSH. Działa program, który sam wysyła przez SMTP, taki jak `msmtp-mta`.

- **`mail()` blokowało procesy PHP przed aktualizacją do wersji 0.5:** uruchom raz ponownie PHP tej witryny, na stronie **Serwer** w części **Usługi**. To kończy wszystko, co tam jeszcze czeka. Program witryny, który już działa, też trzeba uruchomić ponownie. Dla zadania crona, które jeszcze trwa, wybierz **Zatrzymaj**: czekałoby bez końca, a jego następne uruchomienia są w tym czasie pomijane. Sesja SSH czeka, dopóki ktoś jej nie zamknie.
- **Aplikacja sama uruchamia `/usr/sbin/sendmail`,** na przykład Laravel z `MAIL_MAILER=sendmail`: może czekać na Postfiksa bez końca. Tu też użyj SMTP.
- **`mail()` nadal czeka na Postfiksa, chociaż `sendmail_path` nie jest nigdzie ustawione:** poniżej wiersza z ukośnikiem odwrotnym, znakiem `$` albo tekstem, który ciągnie się w następnym wierszu, panel uznaje każdą wzmiankę o `sendmail_path` w tym samym pliku za Twój wybór, nawet komentarz `;sendmail_path =`, z którym `php.ini` jest dostarczany, i zostawia `mail()` bez zmian. Przenieś taki swój wiersz z `php.ini` do osobnego pliku w katalogu `conf.d` obok, na przykład `98-own.ini`, zarówno w `/etc/php/VERSION/fpm`, jak i w `/etc/php/VERSION/cli`, z numerem wersji zamiast `VERSION`.
- **Witryna statyczna i odwrotne proxy nie mają własnego PHP.** Jeśli mimo to jedno z ich zadań crona albo sesja SSH uruchamia `php`, `mail()` może tam czekać na Postfiksa bez końca.

Aby `mail()` uruchamiało inny program dla wszystkich witryn z tą wersją PHP, ustaw `sendmail_path` samodzielnie, na przykład w tych dwóch plikach dla PHP 8.4. Pierwszy jest dla witryn, drugi dla zadań crona, programów i SSH:

```sh
echo 'sendmail_path = "/usr/bin/msmtp -t"' | sudo tee /etc/php/8.4/fpm/conf.d/99-mail.ini /etc/php/8.4/cli/conf.d/99-mail.ini
```

Panel nie rusza tych plików i uwzględnia je w ciągu sześciu godzin. Do tego czasu strona witryny może mówić, że niektóre jej pliki pochodzą jeszcze z wcześniejszej wersji. Dla witryny, która potrzebuje tego już teraz, wybierz tam **Zastosuj ponownie ustawienia**.

- **W wierszu poleceń jedna wersja decyduje o wszystkich,** bo witryna może tam uruchamiać też inne wersje PHP niż własna. Gdy tylko jedna z nich ma inny program w `/etc/php/VERSION/cli` albo w katalogu `cgi` lub `phpdbg` obok, jeśli jest zainstalowany, panel nie rusza `mail()` w wierszu poleceń w żadnej wersji. Tam, gdzie nic nie jest ustawione, `mail()` czeka wtedy na Postfiksa bez końca. Zapisz więc drugi z tych plików dla każdej wersji.
- **Inne opcje niż `-t` i `-i` po `/usr/sbin/sendmail` też liczą się jako inny program,** a przy Postfiksie `mail()` czeka wtedy bez końca.
- **Plik, który podajesz PHP przez `-c` albo `PHPRC`, o niczym nie decyduje:** `sendmail_path` w nim się nie liczy. Zamiast tego napisz `php -d sendmail_path="..."`.
- **PHP, które nie pochodzi z pakietów,** na przykład w `/usr/local`, wymaga tego samego `-d`, bo panel nie zna jego ustawień.

## Gdy nie można zaktualizować PHP

PHP pochodzi z [packages.sury.org](https://packages.sury.org/php/). Jeśli nie można się tam połączyć, mówi o tym strona **Serwer**, a to, co jest zainstalowane, działa dalej. Najpierw poczekaj kilka dni. Jeśli to źródło kiedyś przestanie działać na dobre, zobacz [PHP bez Sury](php-without-sury.md).
