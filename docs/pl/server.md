# Serwer i aktualizacje

Serwer w większości radzi sobie sam. To, co wymaga Twojej uwagi, jest na stronie **Pulpit**, z linkiem do miejsca, w którym to rozwiążesz.

## Pulpit

Na stronie **Pulpit** patrz najpierw na samą górę:

- **To, co niebezpieczne, jest czerwone,** od najgorszego, z przyciskiem, który to rozwiązuje, albo z linkiem do strony, na której to zrobisz. Jeśli ten sam problem dotyczy kilku witryn, jest z tego jeden pasek z ich nazwami, a każda nazwa prowadzi do właściwego miejsca.
- **To, co nie wpuszcza odwiedzających albo Ciebie,** ale nie zagraża serwerowi, jest pomarańczowe i stoi niżej. To na przykład brak reguły zapory dla portu Twoich witryn. Brak reguły dla HTTP/3 albo reguła, którą ktoś dodał przez `ufw`, ma jedynie kropkę przy pozycji **Zapora**.
- **To, czego nie udało się sprawdzić,** wraz z powodem, jest w jednym wierszu pod spodem. Jeśli panel nie mógł czegoś sprawdzić, nigdy nie podaje, że jest w porządku.
- **Może poczekać** ma po jednym wierszu na każdą rzecz, która nie jest niebezpieczna. Wiersz ze strzałką mówi o niej więcej.
- **Wszystko w porządku:** mówi o tym zielony wiersz, jeśli nie ma nic z powyższych. „Wszystko, co sprawdza panel, jest w porządku” pojawia się tylko wtedy, gdy naprawdę wszystko udało się sprawdzić. „Teraz nic nie wymaga Twojej uwagi” znaczy, że jest coś jeszcze, ale nikt nie musi się tym zajmować: [zalecenie](#recommendations), witryna, która jest wyłączona albo właśnie zmieniana, lub reguła zapory spoza panelu. Nieudanego zadania crona nigdy nie ma na pulpicie: mówią o nim strony jego witryny.

Rozwiązany problem znika. Jeśli o jakimś już wiesz i ma zostać tak, jak jest, wybierz obok niego **Ukryj** i potwierdź to kodem: nie ma go wtedy w żadnym [mailu](notifications.md) ani na liście, tylko pod nią, w wierszu, który mówi, ile rzeczy jest ukrytych. **Pokaż znowu** w tym miejscu to cofa. Ukryta jest tylko ta jedna rzecz: jeśli to samo dotknie innej witryny lub usługi, jeśli ostrzeżenie stanie się czerwone albo jeśli problem minie i wróci, pojawi się znowu sam. Nie da się ukryć tego, że agent panelu nie odpowiada, ani tego, że maile nie wychodzą, bo wtedy o niczym innym nikt by się nie dowiedział. Nie da się też ukryć tego, że kopie zapasowe mogą być uszkodzone, ani tego, że witryny mogą nie być od siebie odizolowane.

Niżej są: liczba zaleceń, Twoje witryny według stanu, obciążenie, pamięć i dyski serwera, aktualizacje, zapora, ostatnia kopia zapasowa i ostatnie operacje. Pomarańczowa lub czerwona kropka stoi przed tym, czego dotyczy któreś z ostrzeżeń. „Bez własnych problemów” to witryny, które byłyby w porządku, gdyby nie coś, co nie działa na całym serwerze.

Zaglądaj tam na przykład raz w tygodniu, a serwer niech [wysyła Ci maila](notifications.md), gdy pojawi się coś nowego. Na serwerze to samo mówi `sudo simple-panel status`. System monitoringu może wykonywać to polecenie za Ciebie, zobacz [Stan w wierszu poleceń](status.md).

## Strona Serwer

Strona **Serwer** jest krótka, dopóki wszystko jest w porządku. To, co nie działa, jest u góry na czerwono, z przyciskiem, który to rozwiązuje, albo z opisem, co zrobić. To, co może poczekać, ma pomarańczową kropkę w części, której dotyczy. Wiersz ze strzałką się rozwija i sam mówi, jeśli coś w środku jest inaczej niż zwykle: „Automatyczne aktualizacje: włączone, wyjątki: MariaDB”. To, czego panel nie mógł teraz ustalić, jest wymienione u góry, więc brak informacji nigdy nie wygląda jak porządek. „Wszystko aktualne” i „włączone dla wszystkiego z tej listy” pojawiają się tylko wtedy, gdy to wszystko jest wiadome.

## Prawie pełny dysk

Od 90% zajętości panel ostrzega, a od 95% na czerwono. Dotyczy to także liczby plików, jeśli dysk ma jej limit. Ostrzeżenie wymienia witrynę, która najbardziej urosła w ostatnim tygodniu, jeśli któraś urosła znacznie.

1. Najpierw sprawdź tę witrynę: może to być log, którego nikt nie opróżnia, pamięć podręczna albo pliki przesyłane przez odwiedzających. Strona **Miejsce na dysku** pokazuje, co zajmuje najwięcej, i mówi, jak zwolnić miejsce.
2. Usuń to, co niepotrzebne, albo postaraj się o większy dysk. Ostrzeżenie znika, gdy tylko miejsca jest dość.
3. Jeśli nikt nie wie, dlaczego witryna rośnie, [wyłącz ją](sites.md#turning-a-site-off): ktoś mógł się do niej włamać.
4. Jeśli dysk jest już pełny, zobacz [Pełny dysk](backups.md#the-disk-is-full).

## Co zajmuje miejsce na dysku

Strona **Miejsce na dysku** mówi, na ile zajęty jest każdy dysk w tej chwili, i pokazuje, ile zajmuje każda witryna, od największej. Pod nimi są sama MariaDB, jeśli jest zainstalowana, kopie zapasowe na tym serwerze i wszystko inne. Do tej strony prowadzą **Pulpit**, **Serwer** i **Witryny**. Zakładka **Przegląd** pokazuje te dane dla jednej witryny.

Za każdym razem, gdy otwierasz lub odświeżasz jedną z tych stron, rozmiary są mierzone na nowo, ale nie częściej niż co minutę. Do końca pomiaru stoi tam ostatnia liczba, a nowa sama zajmuje jej miejsce. Strona mówi, kiedy wszystko policzono, a przy pojedynczej liczbie tylko wtedy, gdy było to wcześniej. Pomiar trwa kilka sekund, a przy setkach tysięcy plików kilka minut, bo panel celowo pracuje powoli, żeby odwiedzający tego nie odczuli. Raz w nocy wszystko jest mierzone bez Twojego udziału. Dzięki temu przy liczbie widać też, o ile się zmieniła: „+1,2 GB w 7 dni”.

- **Pliki:** wszystko w katalogu witryny, razem z sesjami i plikami tymczasowymi PHP.
- **MariaDB:** pliki baz danych, które witryna ma tam. Po usunięciu wierszy nie maleją, więc zakładka **Bazy danych** może pokazywać mniej.
- **PostgreSQL:** wszystko, co ma PostgreSQL tej witryny. To więcej, niż pokazuje zakładka **Bazy danych**: około 40 MB bez żadnych danych i dziennik ostatnich zmian, który może urosnąć do 1 GB i więcej, gdy dużo się zapisuje. Pliki też nie maleją po usunięciu wierszy.
- **Logi:** logi serwera WWW i PHP.
- **Co najmniej:** czegoś nie udało się policzyć, na przykład dlatego, że witryna zamknęła dostęp do katalogu albo że trwałoby to ponad dziesięć minut.
- **Wszystko inne:** to, co według dysku jest zajęte, bez wszystkiego powyżej. To system ze swoimi programami, logami i plikami tymczasowymi oraz to, nad czym pracuje przywracanie kopii. Jeśli tego jest dużo, sprawdź to na serwerze.

To polecenie pokazuje największe katalogi witryny, gdy zalogujesz się przez SSH jako jej użytkownik. `cat -v` na końcu zapisuje nietypowe znaki w nazwach jako litery, żeby żadna nazwa nie mogła zrobić nic z Twoim terminalem:

```sh
du -h --max-depth=3 . | sort -h | tail -n 20 | cat -v
```

A to pokazuje największe katalogi całego serwera:

```sh
sudo du -xh --max-depth=3 / | sort -h | tail -n 20 | cat -v
```

Jeśli i to nie pokazuje, gdzie podziało się miejsce, jakiś program zapisuje do pliku, który został usunięty. Miejsce zwolni się po ponownym uruchomieniu tego programu albo serwera.

## Operacje

Każda zmiana na serwerze odbywa się jako operacja. Gdy coś zapiszesz, strona operacji pokazuje postęp i wynik. Możesz opuścić tę stronę: operacja trwa dalej. Strona **Operacje** pokazuje 50 ostatnich.

- **Nie udało się:** komunikat podaje powód. Większość zmian jest wtedy cofana. Gdy usuniesz przyczynę, możesz spróbować ponownie.
- **Przerwano:** w trakcie operacji panel uruchomił się ponownie albo stracił kontakt ze swoim agentem. Zmiana mogła się wykonać w całości, częściowo albo wcale, więc sprawdź wynik, zanim rozpoczniesz operację jeszcze raz.
- **W kolejce:** operacja jeszcze się nie zaczęła. Albo najpierw musi się skończyć inna, a strona mówi, która i dlaczego, albo panel nie może połączyć się ze swoim agentem, czyli usługą, która wprowadza zmiany. Jej stan pokaże na serwerze `sudo systemctl status simple-panel-agent`.

W panelu nikt nie może zatrzymać operacji, nawet takiej, która czeka. Bez JavaScriptu załaduj stronę ponownie, aby zobaczyć postęp.

## Ponowne uruchamianie usług

Strona **Serwer** pokazuje w części **Usługi** serwer WWW, PHP każdej witryny i inne usługi, a także MariaDB, gdy jest już zainstalowana. PHP wszystkich witryn, w których działa jak zwykle, jest w jednym wierszu, który się rozwija. Tak samo PostgreSQL witryn, bo każda witryna, która ma w nim [bazę danych](databases.md), ma własny.

**Uruchom ponownie** najpierw mówi, co zostanie przerwane, i zaczyna dopiero po Twoim potwierdzeniu. Potem sprawdza, czy usługa może wystartować z obecnymi plikami, a jeśli nie, zostawia ją działającą. Tylko dla crona nie ma takiego sprawdzenia. Przy usłudze, która nie działa, przycisk nazywa się **Uruchom**. Niczego to nie przerywa, więc zaczyna się od razu. Jeśli usługa sama wróci, zanim operacja się zacznie, zostanie uruchomiona ponownie.

Ponowne uruchomienie nginx przerywa na chwilę działanie wszystkich witryn i panelu oraz zrywa trwające pobierania. Przy ponownym uruchomieniu PHP żądania tej witryny, na które właśnie odpowiada, mają do 10 sekund na dokończenie, a nowe przez ten czas czekają. Po wdrożeniu nowej wersji projektu nie jest to potrzebne: witryna ma do tego [własne polecenie](deployment.md#why-the-reload-comes-last). Ponowne uruchomienie MariaDB odbiera wszystkim witrynom ich bazy w niej na kilka sekund, a ponowne uruchomienie PostgreSQL tylko jednej witrynie, tej, do której należy. Żadne nie czeka na programy witryn, więc zadanie, które właśnie pracuje, musi sobie z tym poradzić.

[Redis](redis.md) i [programy](programs.md) witryny są na jej zakładkach, a nie na tej liście. Nie ma na niej też SSH ani zapory, bo pomyłka przy nich odcięłaby Ci dostęp.

## Ponowne uruchamianie serwera

Niektóre aktualizacje zaczynają działać dopiero po ponownym uruchomieniu serwera. Pulpit mówi, kiedy tak jest. Otwórz stronę **Serwer**, wybierz **Uruchom ponownie serwer** i wpisz kod. Przez minutę lub dwie nie będą dostępne ani witryny, ani panel.

Jeśli witryna ma [programy](programs.md), które właśnie pracują, może to potrwać nawet dziesięć minut dłużej: mogą najpierw dokończyć swoją pracę, a do tego czasu ich bazy danych i Redis działają. Nie odcinaj w tym czasie zasilania. Wielu dostawców robi właśnie to, gdy uruchamiasz serwer ponownie na ich stronie.

## Reguły sieciowe

Tabela nftables odgradza każdą witrynę od reszty tego serwera i od sieci prywatnych, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). Wczytuje się przy starcie serwera, zanim uruchomi się jakakolwiek witryna, a jeśli coś ją usunie, panel przywraca ją w ciągu kilku sekund.

Jeśli nie da się jej wczytać, pulpit o tym mówi i podaje polecenie, które pokazuje przyczynę. Panel próbuje ponownie co kilka minut. Dopóki to nie zostanie naprawione, nie można utworzyć witryny, a po ponownym uruchomieniu serwera żadna witryna się nie uruchamia.

## Zalecenia

O niektórych rzeczach decydujesz Ty, na przykład o tym, czy SSH przyjmuje hasła. Strona **Serwer** wymienia je w części **Zalecenia**. Każdy wiersz się rozwija i pokazuje, do czego to prowadzi, oraz jedno polecenie. Panel sam niczego z tego nie zmienia.

1. Wybierz **Kopiuj polecenie**.
2. Zaloguj się na serwer przez SSH jako jego administrator, wklej polecenie i naciśnij Enter. Mówi ono, co robi, a na końcu, co się zmieniło.
3. Załaduj stronę ponownie. Gdy ustawienie jest już dobre, zalecenia nie ma.

Każde z tych poleceń możesz wykonać ponownie w dowolnej chwili.

**Ukryj** przenosi zalecenie, z którego nie chcesz skorzystać, pod pozostałe, a **Pokaż znowu** je przywraca. Wraca ono też samo, gdy to samo zepsuje się znowu po tym, jak było w porządku.

To, czego panel nie może ustalić, jest wymienione u góry strony. Nie liczy się jako coś, co jest w porządku.

### Hasła przez SSH

```sh
sudo simple-panel ssh confirm
```

Dopóki SSH przyjmuje hasła, każdy, kto ma do niego dostęp, może próbować zgadnąć któreś z nich. Zaloguj się swoim kluczem i wykonaj polecenie w tej sesji: od tej chwili SSH przyjmuje tylko klucze, a root nie może się logować, chyba że to on jest administratorem. W sesji otwartej w inny sposób polecenie niczego nie zmienia i mówi dlaczego, żeby nie odciąć Ci dostępu. Jeśli potrzebujesz haseł, ukryj to zalecenie. Nic innego przed nimi nie ostrzega i nikt nie dostaje o tym maila.

### Powiadomienia mailem

```sh
sudo simple-panel notify setup
```

Pyta o skrzynkę u dowolnego dostawcy poczty i o Twój adres, po czym wysyła testowy mail. Od tej chwili dostajesz maila, gdy coś wymaga Twojej uwagi, zobacz [Powiadomienia mailem](notifications.md).

## Co ustawia instalator

- **Zegar:** program ustawia go według czasu z internetu, bo gdy zegar odbiega za bardzo, nikt nie może się zalogować. Jeśli pulpit mówi, że zegar nie jest synchronizowany, wykonaj `sudo simple-panel setup`: to polecenie znów włącza ten program. Jeśli po dziesięciu minutach nadal tak jest, sieć, w której jest serwer, blokuje synchronizację czasu: chodzi o NTP, port 123 przez UDP. Zapytaj o to swojego dostawcę.
- **Pamięć wymiany (swap):** plik `/swapfile` o wielkości 2 GB pomaga, gdy pamięć się zapełni. Na dysku, na którym zostało mniej niż 6 GB, nie powstaje. Wtedy [zwolnij miejsce](backups.md#the-disk-is-full) i uruchom instalator ponownie. Każda witryna może użyć najwyżej 512 MB pamięci wymiany na swoje PHP, zadania crona, programy, Redisa i PostgreSQL razem i drugie tyle na swoje sesje SSH. Witryna, która chce za dużo pamięci, nie może więc zająć całej i zabrać jej pozostałym.
- **Witryna, która chce za dużo pamięci:** system kończy jej program, zamiast kazać czekać wszystkim pozostałym. Bez pamięci wymiany dzieje się to wcześniej. Może wtedy trafić na program, który tylko przez chwilę potrzebuje dużo, na przykład skrypt, który wczytuje cały duży plik: jeśli na serwerze z 2 GB nie działa nic innego, jest miejsce na około 600 MB, a z pamięcią wymiany opisaną wyżej na ponad 1 GB. Może też trafić na program, który zajmuje dużo pamięci od dawna, na przykład duży Redis, choćby co noc podczas kopii zapasowej. Redis i programy uruchamiają się potem same. Zwolnij wtedy miejsce i uruchom instalator ponownie, żeby powstała pamięć wymiany, albo daj serwerowi więcej pamięci.
- **Pamięć dla Redisa:** gdy [Redis](redis.md) zapisuje dane na dysk, robi to drugi proces, który dzieli pamięć z pierwszym. Dzięki ustawieniu `vm.overcommit_memory = 1` Linux nigdy nie odmawia jego uruchomienia.

## Pamięć dla baz danych

Instalator nie instaluje serwera baz danych: MariaDB i PostgreSQL pojawiają się razem z [pierwszą bazą](databases.md), która ich potrzebuje. Każdy z nich trzyma potem część swoich danych w pamięci i dzięki temu działa szybko:

- **MariaDB:** do jednej czwartej pamięci serwera. Jeśli serwer dostanie więcej pamięci, uruchom potem ponownie MariaDB na stronie **Serwer**.
- **PostgreSQL:** o wiele mniej, bo każda witryna, która ma w nim bazę, ma własny: od 32 MB do 128 MB na każdy, zależnie od wielkości serwera.

Jeśli ma być więcej albo mniej, wpisz to do własnego pliku, którego panel nigdy nie zmienia. Dla MariaDB jest to `/etc/mysql/mariadb.conf.d/99-own.cnf`. Potem uruchom ponownie MariaDB na stronie **Serwer**:

```ini
[mariadbd]
innodb_buffer_pool_size = 2G
```

O PostgreSQL mówi część [Ustawienia PostgreSQL](own-settings.md#settings-for-postgresql).

## Strefa czasowa

Harmonogramy [zadań crona](cron.md) są w strefie czasowej serwera. Strona **Serwer** pokazuje ją w części **Stan**. Aby ją zmienić, wykonaj na serwerze to polecenie, z nazwą taką jak `Europe/Warsaw` zamiast `Area/City`:

```sh
sudo timedatectl set-timezone Area/City && sudo systemctl restart cron
```

`timedatectl list-timezones` wypisuje wszystkie nazwy. Bez ponownego uruchomienia cron działa dalej w poprzedniej strefie. MariaDB przyjmie nową, gdy następnym razem się uruchomi. PostgreSQL witryn przyjmie ją w ciągu sześciu godzin i uruchomi się w tym celu ponownie.

Sam panel pokazuje czas w strefie Twojej przeglądarki, z wyjątkiem czasów zadań crona.

## Aktualizacje

Aktualizacje instalują się same, codziennie, także aktualizacje panelu. Nie musisz nic robić.

Podczas aktualizacji panelu jego strony są przez kilka sekund niedostępne. Witryny działają dalej. Jeśli nowa wersja zmienia ustawienia PHP, PHP wczytuje je ponownie: żądania, na które właśnie odpowiada, mają do 10 sekund na dokończenie, a nowe przez ten czas czekają.

Serwer sprawdza co 6 godzin i przed każdą instalacją, czy są aktualizacje. Strona **Serwer** pokazuje w części **Aktualizacje**, co czeka, a **Zainstaluj** instaluje to od razu. Twoje własne zmiany w plikach konfiguracyjnych zostają i nic nigdy nie jest usuwane. Usługi, które używają podmienionego pliku, krótko potem same uruchamiają się ponownie: nginx jest przez chwilę niedostępny, co zrywa pobierania, PHP daje żądaniom, na które właśnie odpowiada, do 10 sekund na dokończenie, a PostgreSQL uruchamia się ponownie w jednej witrynie po drugiej. Jeśli usługi nie da się uruchomić ponownie, jej wiersz w części **Usługi** podaje powód, a serwer próbuje jeszcze raz. Jak przebiegła instalacja, mówi strona **Operacje**.

Wstrzymany pakiet nie jest instalowany: ktoś zablokował go przez `apt-mark hold` albo trzeba by dla niego usunąć inne. Strona go wymienia.

Jeśli chcesz wybrać moment, na przykład dlatego, że aktualizacja MariaDB zatrzymuje bazy danych na kilka sekund, rozwiń **Automatyczne aktualizacje** i wybierz **Wyłącz** obok źródła, z którego pochodzi aktualizacja, tutaj MariaDB. Czekają wtedy także aktualizacje bezpieczeństwa z tego źródła, dopóki nie zainstalujesz ich na tej stronie. Aktualizacji bezpieczeństwa samego Debiana nie można w panelu wyłączyć.

Jeśli na serwerze jest repozytorium dodane przez Ciebie, na przykład Dockera, panel nie aktualizuje jego pakietów automatycznie. Gdy coś z niego czeka, strona pokazuje to jako „Inne repozytoria”, a **Zainstaluj** to instaluje.

Jeśli instalacja została przerwana, strona pokazuje u góry **Dokończ instalację**.

### Powrót do wcześniejszej wersji

**Nie instaluj wcześniejszej wersji na późniejszej.** Panel nie uruchamia się z bazą danych zmienioną przez późniejszą wersję i żadne polecenie nie wstawia na jej miejsce wcześniejszej bazy. Witryny działają dalej.

Jeśli już do tego doszło, zainstaluj ponownie późniejszą wersję. Będzie działać dalej od miejsca, w którym skończyła:

```sh
sudo apt-mark unhold simple-panel
sudo apt-get update && sudo apt-get install simple-panel
```

To nie zadziała, jeśli używasz pakietu zbudowanego samodzielnie, bo wtedy żadne repozytorium nie ma panelu: zbuduj późniejszą wersję i zainstaluj ten plik przez `sudo apt install ./simple-panel_VERSION_amd64.deb`.

Jeśli nowa wersja ma błąd, zostaw ją zainstalowaną: witryny nie potrzebują panelu. [Zgłoś błąd](https://github.com/robsonek/simple-panel/issues), żeby naprawiła go następna wersja.

### Skąd pochodzą pakiety

| Co | Skąd |
|---|---|
| PHP | [packages.sury.org](https://packages.sury.org/php/) |
| nginx | [nginx.org](https://nginx.org) |
| MariaDB, gdy któraś witryna chciała mieć w niej bazę | [mariadb.org](https://mariadb.org) |
| PostgreSQL, gdy któraś witryna chciała mieć w nim bazę | [postgresql.org](https://www.postgresql.org) |
| Redis, gdy któraś witryna chciała go mieć | [packages.redis.io](https://packages.redis.io) |
| Panel | własne repozytorium, zobacz [Sprawdzanie, co instalujesz](installation.md#checking-what-you-install) |
| Wszystko inne | Debian |

Aktualizacja bezpieczeństwa nie czeka więc na nową wersję panelu.

## Pliki panelu

Panel sprawdza swoje pliki na serwerze przy starcie i co sześć godzin i zapisuje od nowa każdy, który nie jest taki, jaki ma być: po aktualizacji, a także gdy ktoś go zmienił albo usunął. Każdy jest najpierw testowany, a jeśli nginx, PHP lub fail2ban go odrzuca, zostaje to, co było wcześniej, i witryny działają dalej. Strona **Serwer** mówi o tym wtedy w części **Pliki panelu**.

Własne ustawienia mają [własne pliki](own-settings.md), których panel nigdy nie zmienia.

## Dziennik zdarzeń

Mówi, kto co zrobił, z jakiego adresu i z jakim wynikiem, w panelu i poleceniami panelu na serwerze. Otwórz go przyciskiem **Pokaż** obok pozycji **Dziennik zdarzeń** na końcu strony **Serwer**. Wpisy zostają co najmniej rok. Nie ma w nim tego, co root robi na serwerze poza tym. To, co ktoś wpisze w niewłaściwe pole, na przykład hasło zamiast nazwy, nigdy do niego nie trafia.

## Gdy panel się nie otwiera

Witryny nie potrzebują panelu i działają bez niego dalej. Zaloguj się przez SSH i spróbuj po kolei:

1. Sprawdź, czy działają usługi panelu i co podają:

   ```sh
   sudo systemctl status --no-pager simple-panel simple-panel-agent nginx
   sudo journalctl --no-pager -u simple-panel -u simple-panel-agent -n 50
   ```

2. Sprawdź, czy dysk jest pełny. Jeśli tak, zobacz [Pełny dysk](backups.md#the-disk-is-full):

   ```sh
   df -h
   ```

3. Niech instalator sprawdzi i naprawi serwer:

   ```sh
   sudo simple-panel setup
   ```

Jeśli tylko Ty nie możesz go otworzyć, zobacz [Utracony dostęp](access.md#lost-access).

### Baza danych panelu

Panel trzyma swoje konta, listy witryn, zadań crona, kluczy i otwartych portów, historię operacji i dziennik zdarzeń we własnym pliku, `/var/lib/simple-panel/panel/panel.db`. Jeśli log panelu mówi, że tej bazy danych nie da się użyć, plik jest uszkodzony albo utworzyła go inna wersja panelu. Witryny go nie potrzebują i nic z nich nie przepada.

**Jeśli log mówi, że bazy nie udało się zmienić dla tej wersji** („could not be changed for this version”), zostaw plik tam, gdzie jest. Jest taki jak przed aktualizacją i nic z niego nie przepadło. Witryny działają dalej. [Zgłoś błąd](https://github.com/robsonek/simple-panel/issues) razem z tym wierszem logu: naprawi go nowa wersja panelu, a panel uruchomi się wtedy ze wszystkim, co miał.

Jeśli polecenie mówi, że panel nadal działa w wersji sprzed aktualizacji („still runs in its version from before the update”), też zostaw plik i uruchom polecenie, które jest tam podane.

Jeśli właśnie zainstalowano wcześniejszą wersję, zainstaluj z powrotem późniejszą, zobacz [wyżej](#going-back-to-an-earlier-version). W innym wypadku najpierw odłóż ten plik na bok:

```sh
sudo systemctl stop simple-panel.socket simple-panel.service
sudo mkdir -m 700 /root/panel-database
sudo sh -c 'mv /var/lib/simple-panel/panel/panel.db* /root/panel-database/'
```

Potem są dwie drogi:

- **Weź plik z ostatniej kopii zapasowej panelu.** Wszystko jest wtedy tak jak w chwili jej utworzenia. Działa to, jeśli panel miał wtedy obecną wersję albo wcześniejszą, ale nie starszą niż 0.8.0:

  ```sh
  sudo env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel restore latest --host simple-panel --target /root/panel-backup
  sudo install -o simple-panel -g simple-panel -m 600 /root/panel-backup/panel/panel.db /var/lib/simple-panel/panel/panel.db
  sudo systemctl start simple-panel.socket simple-panel.service
  ```

- **Zacznij od nowej.** `sudo simple-panel setup` wypisuje link do pierwszego konta. Panel przejmuje potem witryny, które są na serwerze, z ich zadaniami crona, kluczami, Redisem i programami. Własne porty otwórz ponownie na stronie **Zapora**. Pozostałe konta, klucze dostępu, historia i dziennik zdarzeń przepadają.
