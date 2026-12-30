# Serwer i aktualizacje

Serwer w większości radzi sobie sam. To, co wymaga Twojej uwagi, jest na stronie **Pulpit**, z linkiem do miejsca, w którym to rozwiążesz.

## Pulpit

Na stronie **Pulpit** patrz najpierw na samą górę:

- **To, co niebezpieczne, jest czerwone,** od najgorszego, z przyciskiem, który to rozwiązuje, albo z linkiem do strony, na której to zrobisz. Jeśli ten sam problem dotyczy kilku witryn, jest z tego jeden pasek z ich nazwami, a każda nazwa prowadzi do właściwego miejsca.
- **To, co nie wpuszcza odwiedzających albo Ciebie,** ale nie zagraża serwerowi, jest pomarańczowe i stoi niżej. To na przykład reguła zapory, która zamyka port Twoich witryn. Port otwarty tylko dla niektórych sieci albo zamknięty dla HTTP/3 ma jedynie kropkę przy pozycji **Zapora**.
- **To, czego nie udało się sprawdzić,** wraz z powodem, jest w jednym wierszu pod spodem. Jeśli panel nie mógł czegoś sprawdzić, nigdy nie podaje, że jest w porządku.
- **Może poczekać** ma po jednym wierszu na każdą rzecz, która nie jest niebezpieczna. Wiersz ze strzałką mówi o niej więcej.
- **Wszystko w porządku:** mówi o tym zielony wiersz, jeśli nie ma nic z powyższych. „Wszystko, co sprawdza panel, jest w porządku” pojawia się tylko wtedy, gdy naprawdę wszystko udało się sprawdzić. „Teraz nic nie wymaga Twojej uwagi” znaczy, że jest coś jeszcze, ale nikt nie musi się tym zajmować: [zalecenie](#recommendations), witryna, która jest wyłączona albo właśnie zmieniana, lub zapora, która do SSH wpuszcza tylko Ciebie. Nieudanego zadania crona nigdy nie ma na pulpicie: mówią o nim strony jego witryny.

Rozwiązany problem znika. Niżej są: liczba zaleceń, Twoje witryny według stanu, obciążenie, pamięć i dyski serwera, aktualizacje, zapora, ostatnia kopia zapasowa i ostatnie operacje. Pomarańczowa lub czerwona kropka stoi przed tym, czego dotyczy któreś z ostrzeżeń. „Bez własnych problemów” to witryny, które byłyby w porządku, gdyby nie coś, co nie działa na całym serwerze.

Zaglądaj tam na przykład raz w tygodniu, a serwer niech [wysyła Ci maila](notifications.md), gdy pojawi się coś nowego. Na serwerze to samo mówi `sudo simple-panel status`. System monitoringu może wykonywać to polecenie za Ciebie, zobacz [Stan w wierszu poleceń](status.md).

## Strona Serwer

Strona **Serwer** jest krótka, dopóki wszystko jest w porządku. To, co nie działa, jest u góry na czerwono, z przyciskiem, który to rozwiązuje, albo z opisem, co zrobić. To, co może poczekać, ma pomarańczową kropkę w części, której dotyczy. Wiersz ze strzałką się rozwija i sam mówi, jeśli coś w środku jest inaczej niż zwykle: „Automatyczne aktualizacje: włączone, wyjątki: MariaDB”. To, czego panel nie mógł teraz ustalić, jest wymienione u góry, więc brak informacji nigdy nie wygląda jak porządek. „Wszystko aktualne” i „włączone dla wszystkiego z tej listy” pojawiają się tylko wtedy, gdy to wszystko jest wiadome.

## Dysk, który się zapełnia

Panel sprawdza dyski co dziesięć minut i ostrzega, zanim któryś się zapełni: „Dysk z katalogiem / zapełni się za mniej więcej 5 godzin”. Robi to, jeśli zajętość dysku wciąż rosła i w tym tempie wkrótce zabraknie miejsca:

| Rośnie od | Zapełni się w ciągu |
|---|---|
| półtorej godziny | 2 godzin |
| 8–10 godzin | doby |
| 4–5 dni | 2 tygodni |

Przesyłanie plików albo wdrożenie nowej wersji witryny kończy się wcześniej, więc nie wywołuje ostrzeżenia. Nocna kopia zapasowa, która jest potem usuwana, nie wywołuje go od drugiej nocy. Duża kopia, która powstaje tylko raz w tygodniu, może je wywołać za każdym razem. W przypadku z ostatniego wiersza tabeli panel liczy od tego, ile miejsca zostało w najgorszym momencie ostatniej doby, bo właśnie o tej porze miejsca zabraknie najwcześniej. Ostrzeżenie podaje, ile go było.

Nie wszystko da się przewidzieć. W tych przypadkach pojawi się tylko ostrzeżenie o pełnym dysku, od 85% zajętości:

- witryna zapełnia dysk w ciągu godziny lub dwóch albo w kilku dużych krokach. Kroki, między którymi mijają ponad trzy godziny, liczą się dopiero po czterech dniach,
- dysk zapełnia się o tej samej godzinie, o której dzień wcześniej tyle samo miejsca zajęła kopia zapasowa,
- coś rośnie tylko w jeden dzień tygodnia, na przykład cotygodniowa kopia, która zostaje. O tym, co rośnie tylko w dni robocze, panel może ostrzec późno, a przez weekend ostrzeżenie może zniknąć.

Co zrobić:

1. Sprawdź witrynę, którą wymienia ostrzeżenie: może to być log, którego nikt nie opróżnia, pamięć podręczna albo pliki przesyłane przez odwiedzających. Ostrzeżenie wymienia witrynę dopiero wtedy, gdy jest pewne, o ile urosła, a to zwykle trwa kilka godzin. Do tego czasu strona **Miejsce na dysku** pokazuje, co jest duże.
2. Usuń to, co niepotrzebne, albo postaraj się o większy dysk. Strona **Miejsce na dysku** mówi, jak zwolnić miejsce. Jeśli znów jest go dość, ostrzeżenie znika w ciągu dziesięciu minut. W przeciwnym razie znika, gdy zajętość dysku przez pewien czas nie rośnie: po 40 minutach, 4 godzinach lub dwóch dniach, odpowiednio dla trzech wierszy tabeli.
3. Jeśli nikt nie wie, dlaczego witryna rośnie, [wyłącz ją](sites.md#turning-a-site-off): ktoś mógł się do niej włamać.
4. Jeśli dysk jest już pełny, zobacz [Pełny dysk](backups.md#the-disk-is-full).

Witryna może sprawić, że jej pliki nie zostaną policzone, na przykład w katalogu, do którego zamknęła dostęp. Ostrzeżenie podaje, że takich witryn nie policzono w całości.

## Co zajmuje miejsce na dysku

Strona **Miejsce na dysku** pokazuje, ile zajmuje każda witryna, od największej, a pod nimi kopie zapasowe na tym serwerze, samą MariaDB i wszystko inne. Witryny od jedenastej w górę są w jednym wierszu, który się rozwija. Podaje on, ile zajmują razem, i ma pomarańczową kropkę, jeśli któraś z tych liczb jest stara albo niepełna lub jeśli niektórych brakuje. Jeśli dyskowi bliżej do limitu liczby plików niż do limitu miejsca, na początku stoją te liczby i witryny z największą liczbą plików. Gdy dysk jest pełny albo się zapełnia, góra strony mówi, jakiej części zajętego miejsca lista nie wyjaśnia, co urosło, o ile to wiadomo, i co od razu zwolni miejsce. Jeśli nie urosło nic z tego, co jest liczone, sprawdź **Wszystko inne**: poniższe polecenia pokażą, co się na to składa. Do tej strony prowadzą **Pulpit**, **Serwer** i **Witryny**. Zakładka **Przegląd** pokazuje te dane dla jednej witryny.

- **Pliki:** wszystko w katalogu witryny, razem z sesjami i plikami tymczasowymi PHP. Pliki tymczasowe, które usługi witryny trzymają gdzie indziej, są podane osobno.
- **Bazy danych:** pliki MariaDB. Po usunięciu wierszy nie maleją, więc zakładka **Bazy danych** może pokazywać mniej.
- **Logi:** logi serwera WWW i PHP.
- **Co najmniej:** czegoś nie udało się policzyć, na przykład dlatego, że witryna zamknęła dostęp do katalogu, że wszystkiego było za dużo, by to przejrzeć, albo że ostatnie liczenie się nie udało. Strona mówi, czego brakuje. To, czego jeszcze nie policzono albo o czym nic nie wiadomo, ma własny wiersz bez liczby. Jeśli w katalogu witryny jest zamontowany osobny dysk, jej pliki nie są na tej stronie liczone i strona o tym mówi.
- **Wszystko inne:** to, co według dysku jest zajęte, bez wszystkiego powyżej. To system ze swoimi programami, logami i plikami tymczasowymi oraz to, nad czym pracuje przywracanie kopii. Jeśli coś powyżej nie jest pewne, przy tej liczbie stoi „Najwyżej”. Dysk jest pytany w tej chwili, a witryny policzono kilka godzin temu, więc liczba nie jest dokładna. Jeśli jest duża, sprawdź to na serwerze.

To polecenie pokazuje największe katalogi witryny, gdy zalogujesz się przez SSH jako jej użytkownik. `cat -v` na końcu zapisuje nietypowe znaki w nazwach jako litery, żeby żadna nazwa nie mogła zrobić nic z Twoim terminalem:

```sh
du -h --max-depth=3 . | sort -h | tail -n 20 | cat -v
```

A to pokazuje największe katalogi całego serwera:

```sh
sudo du -xh --max-depth=3 / | sort -h | tail -n 20 | cat -v
```

Jeśli i to nie pokazuje, gdzie podziało się miejsce, jakiś program zapisuje do pliku, który został usunięty. Miejsce zwolni się po ponownym uruchomieniu tego programu albo serwera.

Witryny są liczone co sześć godzin, a wcześniej, gdy zajętość dysku mocno się zmieniła albo dysk zapełni się w ciągu doby. Liczenie celowo jest powolne, żeby odwiedzający go nie odczuli: dla wszystkich witryn razem zajmuje najwyżej jedną dwudziestą czasu, a w tych dwóch przypadkach najwyżej jedną dziesiątą. Od razu odbywa się tylko pierwsze liczenie witryny. Przy wielu witrynach, z których każda ma setki tysięcy plików, liczba może więc mieć kilka dni, a nawet tygodni. Strona pokazuje, kiedy policzono każdą z nich, i zaznacza, jeśli było to ponad tydzień temu. Nowa witryna jest liczona w ciągu kilku minut albo gdy tylko skończy się liczenie innej. Kopie zapasowe na tym serwerze są liczone równolegle z witrynami, najwyżej przez pół godziny. W czasie tworzenia kopii, przywracania albo usuwania witryny jej liczenie czeka. Na dysku z XFS lub Btrfs kopie pliku mogą dzielić to samo miejsce, a tutaj każda z nich liczy się w całości.

## Operacje

Każda zmiana na serwerze odbywa się jako operacja. Gdy coś zapiszesz, strona operacji pokazuje postęp i wynik. Możesz opuścić tę stronę: operacja trwa dalej. Strona **Operacje** pokazuje 50 ostatnich.

- **Nie udało się:** komunikat podaje powód. Większość zmian jest wtedy cofana. Gdy usuniesz przyczynę, możesz spróbować ponownie.
- **Przerwano:** w trakcie operacji panel uruchomił się ponownie albo stracił kontakt ze swoim agentem. Zmiana mogła się wykonać w całości, częściowo albo wcale, więc sprawdź wynik, zanim rozpoczniesz operację jeszcze raz.
- **W kolejce:** operacja jeszcze się nie zaczęła. Albo najpierw musi się skończyć inna, a strona mówi, która i dlaczego, albo panel nie może połączyć się ze swoim agentem, czyli usługą, która wprowadza zmiany. Jej stan pokaże na serwerze `sudo systemctl status simple-panel-agent`.

W panelu nikt nie może zatrzymać operacji, nawet takiej, która czeka. Bez JavaScriptu załaduj stronę ponownie, aby zobaczyć postęp.

## Ponowne uruchamianie usług

Strona **Serwer** pokazuje w części **Usługi** serwer WWW, bazę danych, PHP każdej witryny i inne usługi. PHP wszystkich witryn, w których działa jak zwykle, jest w jednym wierszu, który się rozwija.

**Uruchom ponownie** najpierw mówi, co zostanie przerwane, i zaczyna dopiero po Twoim potwierdzeniu. Potem sprawdza, czy usługa może wystartować z obecnymi plikami, a jeśli nie, zostawia ją działającą. Tylko dla crona nie ma takiego sprawdzenia. Przy usłudze, która nie działa, przycisk nazywa się **Uruchom**. Niczego to nie przerywa, więc zaczyna się od razu. Jeśli usługa sama wróci, zanim operacja się zacznie, zostanie uruchomiona ponownie.

Ponowne uruchomienie nginx przerywa na chwilę działanie wszystkich witryn i panelu oraz zrywa trwające pobierania. Przy ponownym uruchomieniu PHP żądania tej witryny, na które właśnie odpowiada, mają do 10 sekund na dokończenie, a nowe przez ten czas czekają. Po wdrożeniu nowej wersji projektu nie jest to potrzebne: witryna ma do tego [własne polecenie](deployment.md#why-the-reload-comes-last). Ponowne uruchomienie MariaDB odbiera witrynom bazy danych na kilka sekund. Nie czeka na programy witryn, więc zadanie, które właśnie pracuje, musi sobie z tym poradzić.

[Redis](redis.md) i [programy](programs.md) witryny są na jej zakładkach, a nie na tej liście. Nie ma na niej też SSH ani zapory, bo pomyłka przy nich odcięłaby Ci dostęp.

## Ponowne uruchamianie serwera

Niektóre aktualizacje zaczynają działać dopiero po ponownym uruchomieniu serwera. Pulpit mówi, kiedy tak jest. Otwórz stronę **Serwer**, wybierz **Uruchom ponownie serwer** i wpisz kod. Przez minutę lub dwie nie będą dostępne ani witryny, ani panel.

Jeśli witryna ma [programy](programs.md), które właśnie pracują, może to potrwać nawet dziesięć minut dłużej: mogą najpierw dokończyć swoją pracę, a do tego czasu ich bazy danych i Redis działają. Nie odcinaj w tym czasie zasilania. Wielu dostawców robi właśnie to, gdy uruchamiasz serwer ponownie na ich stronie.

## Zalecenia

Niektóre ustawienia serwera nie należą do panelu, ale witryny od nich zależą. Jeśli któreś jest złe, strona **Serwer** mówi o tym w części **Zalecenia**. Każdy wiersz się rozwija i pokazuje, do czego to prowadzi, oraz jedno polecenie, które to poprawia. Panel nie zmienia tych ustawień sam. Tylko [zalecenie o otwartych witrynach](#sites-that-reach-everything) realizuje się w panelu i nie ma ono polecenia.

1. Wybierz **Kopiuj polecenie**.
2. Zaloguj się na serwer przez SSH jako jego administrator, wklej polecenie i naciśnij Enter. Mówi ono, co robi, a na końcu, co się zmieniło.
3. Załaduj stronę ponownie. Gdy ustawienie jest już dobre, zalecenia nie ma.

Każde z tych poleceń możesz wykonać ponownie w dowolnej chwili. Jeśli coś się nie uda albo naciśniesz Ctrl-C, polecenie cofa to, co zrobiło, i mówi dlaczego. Tylko program ustawiający zegar, raz włączony, pozostaje włączony.

Zły czas jest też ostrzeżeniem na pulpicie, bo gdy zegar odbiega za bardzo, nikt nie może się zalogować. W pierwszych minutach po starcie serwera nie wiadomo jeszcze, czy coś ten zegar ustawia.

**Ukryj** przenosi zalecenie, z którego nie chcesz skorzystać, pod pozostałe, a **Pokaż znowu** je przywraca. Wraca ono też samo, gdy panel zalecałby już coś innego, na przykład dlatego, że MariaDB potrzebuje teraz dwa razy tyle, albo gdy to samo zepsuje się znowu po tym, jak było w porządku.

To, czego panel nie może ustalić, na przykład dlatego, że MariaDB nie działa, jest wymienione u góry strony. Nie liczy się jako coś, co jest w porządku.

### Witryny, które mogą łączyć się ze wszystkim

„3 witryny mogą łączyć się ze wszystkim na tym serwerze” wymienia witryny, których [sieć jest otwarta](sites.md#what-a-site-reaches). Mogą też łączyć się ze wszystkim w sieci prywatnej serwera. Kto włamie się do jednej z nich, dostanie się stamtąd do Twoich innych aplikacji i serwerów. To zalecenie, a nie ostrzeżenie: nic nie jest zepsute i nikt nie dostaje o tym maila.

1. Wybierz pierwszą witrynę: otworzy się jej zakładka **Sieć**. Tam wybierz **Zamknij sieć**. Zakładka i pytanie mówią, co przestanie działać.
2. Wypróbuj witrynę. Jeśli jakieś połączenie jest odrzucane, [zezwól tylko na nie](sites.md#if-something-is-refused).
3. Gdy masz pewność, że pierwsza działa, przejdź do następnej.

Jeśli ukryjesz to zalecenie, pozostanie ukryte, także dla kolejnych witryn, dopóki choć jedna witryna jest otwarta. Nie ma go, gdy nie da się wczytać opisanych niżej reguł, bo wtedy żadnej witryny nie można zamknąć.

### Reguły sieciowe

Panel zapisuje w tabeli nftables, z czym mogą łączyć się witryny na tym serwerze. Na serwerze, którego system nie zna takich reguł, na przykład w niektórych kontenerach, nie jest to możliwe i nie ma czego naprawiać: ukryj to zalecenie. Wszystkie witryny działają tam jak zwykle, ale [nie można zamknąć sieci żadnej z nich](sites.md#what-a-site-reaches): nowa witryna jest tam otwarta, a jej utworzenie wymaga kodu. Na każdym innym serwerze panel co kilka minut próbuje wczytać je ponownie.

### Hasła przez SSH

```sh
sudo simple-panel ssh confirm
```

Dopóki SSH przyjmuje hasła, każdy, kto ma do niego dostęp, może próbować zgadnąć któreś z nich. Zaloguj się swoim kluczem i wykonaj polecenie w tej sesji: od tej chwili SSH przyjmuje tylko klucze, a root nie może się logować, chyba że to on jest administratorem. W sesji otwartej w inny sposób polecenie niczego nie zmienia i mówi dlaczego, żeby nie odciąć Ci dostępu. Jeśli potrzebujesz haseł, ukryj to zalecenie. Nic innego przed nimi nie ostrzega i nikt nie dostaje o tym maila.

### Zegar

```sh
sudo simple-panel server clock
```

Włącza program, który ustawia zegar, a jeśli żadnego nie ma, instaluje `systemd-timesyncd`. Trwa to najwyżej dwie minuty. Jeśli zegar nadal nie jest ustawiony, sieć serwera nie przepuszcza czasu: chodzi o NTP, port 123 przez UDP. Zapytaj o to swojego dostawcę.

### Pamięć wymiany (swap)

```sh
sudo simple-panel server swap
```

Tworzy plik `/swapfile` o wielkości 2 GB, który jest używany także po ponownym uruchomieniu serwera. Jeśli taki plik już jest, używa go. Jeśli to niemożliwe albo plik mógł otworzyć ktoś inny niż root, tworzy nowy, a poprzedni usuwa. Potrzebuje 4 GB wolnego miejsca, a strona zaleca to od 6 GB wolnego. [Pełny dysk](backups.md#the-disk-is-full) mówi, jak zwolnić miejsce.

Każda witryna może użyć najwyżej 512 MB pamięci wymiany na swoje PHP, zadania crona, programy i Redisa razem i drugie tyle na swoje sesje SSH. Witryna, która chce za dużo pamięci, nie może więc zapełnić jej wszystkim innym.

### Pamięć dla MariaDB

```sh
sudo simple-panel server mariadb-memory 1152M
```

Na stronie jest rozmiar odpowiedni dla Twojego serwera: tyle, ile zajmują dane, i jedna czwarta więcej, ale najwyżej jedna czwarta pamięci. Strona zaleca więcej, gdy danych jest o połowę więcej, niż MariaDB może trzymać w pamięci, a mniej, gdy MariaDB może zająć ponad 60% pamięci i na wszystko inne zostaje mniej niż 8 GB.

MariaDB uruchamia się przy tym ponownie, więc przez kilka sekund witryny nie mają bazy danych: wybierz spokojną chwilę. Polecenie najpierw sprawdza konfigurację MariaDB, czeka na tworzenie kopii lub przywracanie, które jej potrzebuje, i wraca do poprzedniego rozmiaru, jeśli MariaDB nie wystartuje z nowym.

Rozmiar jest w pliku `/etc/mysql/mariadb.conf.d/95-buffer-pool.cnf`. Ten plik należy do Ciebie: nie zmienia go ani panel, ani aktualizacja. Aby cofnąć zmianę, usuń go i uruchom ponownie MariaDB na stronie **Serwer**. Jeśli rozmiar ustawia też inny plik o nazwie późniejszej w kolejności, polecenie go wymienia i niczego nie zmienia.

### Pamięć dla Redisa

```sh
sudo simple-panel server overcommit
```

Strona zaleca to tylko wtedy, gdy któraś witryna ma [Redisa](redis.md). Gdy Redis zapisuje dane na dysk, robi to drugi proces, który dzieli pamięć z pierwszym. Bez tego ustawienia Linux może odmówić jego uruchomienia, choć ten proces prawie nie potrzebuje własnej pamięci. Wtedy dane nie są zapisywane: awaria oznacza utratę wszystkiego od ostatniego zapisu albo pliki Redisa stale rosną. Polecenie niczego nie przerywa.

Ustawienie to `vm.overcommit_memory = 1` w pliku `/etc/sysctl.d/95-overcommit.conf` i dotyczy wszystkich programów na serwerze. Ten plik należy do Ciebie: nie zmienia go ani panel, ani aktualizacja. Aby cofnąć zmianę, usuń go i uruchom ponownie serwer. Jeśli inny plik ma już to ustawienie, zostaje on, a nowy nie powstaje. Jeśli plik o nazwie późniejszej w kolejności ma inną wartość, polecenie go wymienia i niczego nie zmienia.

### Numery kont

```sh
sudo simple-panel server user-numbers
```

Każde konto na serwerze ma numer, a te od 20000 do 29999 są przeznaczone dla witryn. `useradd` daje nowemu kontu numer o jeden wyższy od najwyższego, więc po utworzeniu pierwszej witryny konto człowieka dostaje jeden z nich. Polecenie ustawia `UID_MAX` i `GID_MAX` w `/etc/login.defs` na 19999, dzięki czemu nowe konta znów dostają niższe numery. Na nowym serwerze instalator robi to samo. Na serwerze, który ma już panel, instalator nic w tym nie zmienia i podaje to polecenie. Istniejące konta zachowują swój numer i nic nie jest przerywane. `adduser` liczy od dołu i niczego nie potrzebuje.

Ten plik należy do Ciebie. Polecenie obniża to, co jest wyższe niż 19999, a niższy limit ustawiony przez Ciebie zostawia. Jeśli przy przejściu na następną wersję Debian zapyta, co zrobić z tym plikiem, zachowaj swój albo wykonaj potem polecenie jeszcze raz.

Jeśli konto człowieka ma już taki numer, strona je wymienia. Nadal może ono robić wszystko to, co wcześniej, i możesz to zalecenie ukryć. Strona wymienia też konto, które ma dokładnie ten sam numer co witryna: liczy się ono jako ta witryna. Jak dać mu inny numer, mówi część [Konta dla ludzi](own-settings.md#accounts-for-people).

### Powiadomienia mailem

```sh
sudo simple-panel notify setup
```

Pyta o skrzynkę u dowolnego dostawcy poczty i o Twój adres, po czym wysyła testowy mail. Od tej chwili dostajesz maila, gdy coś wymaga Twojej uwagi, zobacz [Powiadomienia mailem](notifications.md).

To, co ma do powiedzenia Let's Encrypt, przychodzi na inny adres, wspólny dla całego serwera, a nie dla jednej witryny: strona **Serwer** pokazuje go w części **Więcej** jako **E-mail dla Let's Encrypt**.

## Strefa czasowa

Harmonogramy [zadań crona](cron.md) są w strefie czasowej serwera. Strona **Serwer** pokazuje ją w części **Stan**. Aby ją zmienić, wykonaj na serwerze to polecenie, z nazwą taką jak `Europe/Warsaw` zamiast `Area/City`:

```sh
sudo timedatectl set-timezone Area/City && sudo systemctl restart cron
```

`timedatectl list-timezones` wypisuje wszystkie nazwy. Bez ponownego uruchomienia cron działa dalej w poprzedniej strefie. MariaDB przyjmie nową, gdy następnym razem się uruchomi.

Sam panel pokazuje czas w strefie Twojej przeglądarki, z wyjątkiem czasów zadań crona.

## Aktualizacje

Aktualizacje instalują się same, codziennie, także aktualizacje panelu. Nie musisz nic robić.

Podczas aktualizacji panelu jego strony są przez kilka sekund niedostępne. Witryny działają dalej. Jeśli nowa wersja zmienia ustawienia PHP, jak zrobiła to 0.5, PHP wczytuje je ponownie: żądania, na które właśnie odpowiada, mają do 10 sekund na dokończenie, a nowe przez ten czas czekają.

Serwer sprawdza co 6 godzin i przed każdą instalacją, czy są aktualizacje. Strona **Serwer** pokazuje w części **Aktualizacje**, co czeka, a **Zainstaluj** instaluje to od razu. Twoje własne zmiany w plikach konfiguracyjnych zostają i nic nigdy nie jest usuwane. Usługi, które używają podmienionego pliku, krótko potem same uruchamiają się ponownie: nginx jest przez chwilę niedostępny, co zrywa pobierania, a PHP daje żądaniom, na które właśnie odpowiada, do 10 sekund na dokończenie. Jeśli usługi nie da się uruchomić ponownie, jej wiersz w części **Usługi** podaje powód, a serwer próbuje jeszcze raz. Jak przebiegła instalacja, mówi strona **Operacje**.

Wstrzymany pakiet nie jest instalowany: ktoś zablokował go przez `apt-mark hold` albo trzeba by dla niego usunąć inne. Strona go wymienia.

Jeśli chcesz wybrać moment, na przykład dlatego, że aktualizacja MariaDB zatrzymuje bazy danych na kilka sekund, rozwiń **Automatyczne aktualizacje** i wybierz **Wyłącz** obok źródła, z którego pochodzi aktualizacja, tutaj MariaDB. Czekają wtedy także aktualizacje bezpieczeństwa z tego źródła, dopóki nie zainstalujesz ich na tej stronie. Aktualizacji bezpieczeństwa samego Debiana nie można w panelu wyłączyć.

Jeśli na serwerze jest repozytorium dodane przez Ciebie, na przykład Dockera, panel nie aktualizuje jego pakietów automatycznie. Gdy coś z niego czeka, strona pokazuje to jako „Inne repozytoria”, a **Zainstaluj** to instaluje.

Jeśli instalacja została przerwana, strona pokazuje u góry **Dokończ instalację**.

### Powrót do wcześniejszej wersji

**Nie instaluj wcześniejszej wersji na późniejszej.** Panel nie uruchamia się z bazą danych zmienioną przez późniejszą wersję i żadne polecenie nie wstawia na jej miejsce wcześniejszej bazy. Witryny działają dalej. Tak jest przy powrocie z 0.6 do 0.5 i z 0.5 do 0.4. Po powrocie do 0.4 dochodzi jeszcze to:

- Witryna z zamkniętą siecią pozostaje zamknięta, także po ponownym uruchomieniu serwera. Ale nic nie może już zezwolić jej na więcej, a jeśli coś innego usunie reguły, nic nie przywróci ich przed następnym uruchomieniem serwera i do tego czasu witryna jest otwarta.
- Kopii zapasowych witryny z zamkniętą siecią, które utworzyła wersja 0.5 lub późniejsza, nie można przywrócić. Kopie innych witryn można, ale dopóki jakakolwiek witryna na serwerze ma zamkniętą sieć, przywrócona też ma zamkniętą, aż wróci późniejsza wersja.
- Jeśli kopie zapasowe mają ustawione [tygodnie lub miesiące](backups.md#keeping-backups-for-longer), żadna stara kopia nie jest usuwana i dysk w końcu się zapełnia.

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
| MariaDB | [mariadb.org](https://mariadb.org) |
| Redis, gdy ma go któraś witryna | [packages.redis.io](https://packages.redis.io) |
| Panel | własne repozytorium, zobacz [Sprawdzanie, co instalujesz](installation.md#checking-what-you-install) |
| Wszystko inne | Debian |

Aktualizacja bezpieczeństwa nie czeka więc na nową wersję panelu.

## Pliki panelu

Po aktualizacji panel zapisuje swoje pliki na serwerze od nowa, ale nigdy takiego, który ktoś zmienił ręcznie. Te pliki są wymienione w części **Pliki panelu** na stronie **Serwer**. **Zapisz ponownie** zastępuje taki plik wersją panelu, a zmiana przepada. Pliki witryny są na jej zakładce **Przegląd**.

O zmianach, które zostają, mówi strona [Własne ustawienia](own-settings.md).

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
