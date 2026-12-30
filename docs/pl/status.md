# Stan w wierszu poleceń

`simple-panel status` mówi bez przeglądarki, co wymaga uwagi. Przydaje się w sesji SSH, w skryptach i w systemie, który pilnuje Twoich serwerów i daje Ci znać, gdy coś nie działa. Polecenie tylko sprawdza i niczego nie zmienia. Jeśli nie masz takiego systemu, serwer może sam [wysyłać Ci maile](notifications.md), ale nie wtedy, gdy nie działa. Raport jest zawsze po angielsku, więc ta strona podaje jego słowa w tym języku i wyjaśnia, co znaczą.

## Cały serwer

Wykonaj na serwerze:

```sh
sudo simple-panel status
```

Na początku jest wszystko, przed czym ostrzega **Pulpit**, i to, czego nie udało się ustalić. To, dla czego nie warto nikogo budzić, jest tylko na pulpicie: że nie udała się zmiana zapory i że reguła zapory zamyka port potrzebny samemu serwerowi. Niżej są dane serwera i po jednym wierszu na każdą witrynę.

Aby dowiedzieć się więcej o jednej witrynie, dopisz jej domenę. Raport wymienia wtedy także zadania crona i kopie zapasowe tej witryny, które się nie udały, oraz to, co na serwerze jest inne, niż zostawił panel:

```sh
sudo simple-panel status example.com
```

Polecenie działa także wtedy, gdy interfejs WWW panelu nie działa, i mówi o tym. Mówi też, jeśli nie działa agent, czyli część panelu, która zarządza serwerem. Prawie nic innego nie da się wtedy ustalić i każda z tych rzeczy jest wymieniona.

## Twoja własna witryna

Użytkownik witryny ma to samo polecenie, bez `sudo` i bez domeny, w sesji SSH, w zadaniu crona, w programie i w PHP:

```sh
simple-panel status
```

Pokazuje ono tylko tę witrynę: PHP i jego limity, pamięć i procesy, zajęte miejsce na dysku, programy, Redisa, zadania crona, z czym może łączyć się w sieci, certyfikat, kopie zapasowe i różnice. O innych witrynach nie mówi nic. Jeśli przyczynę problemu Twojej witryny może znać tylko administrator, polecenie mówi, że problem jest, a resztę administrator widzi w panelu. Nie mówi o tym, co nie działa na całym serwerze.

W ciągu dziesięciu sekund polecenie daje tylko kilka odpowiedzi, jedną po drugiej. Skrypt, który pyta bez przerwy, czeka więc coraz dłużej.

## Z czym łączy się witryna

Wiersz „Network” witryny zawiera „open” (sieć otwarta) albo „closed” (sieć zamknięta), a przy zamkniętej także wyjątki, zobacz [Z czym łączy się witryna](sites.md#what-a-site-reaches). Otwarta witryna to nie problem, więc nie zmienia kodu wyjścia. W raporcie o całym serwerze wszystkie otwarte witryny razem są jednym zaleceniem.

„closed by its settings” („zamknięta według ustawień”) znaczy, że serwer ma zamykać sieć, ale nie ma pewności, czy reguły, które to robią, są na miejscu. Jeśli coś jest z nimi nie tak, jest to wśród problemów. Podobnie „open by its settings” („otwarta według ustawień”) to witryna, której połączenia mogą być jeszcze odrzucane, bo przy otwieraniu nie udało się zmienić reguł. Użytkownik witryny zawsze widzi „by its settings”: jak chroniony jest serwer, dowiaduje się tylko jego administrator.

Jeśli coś w Twojej witrynie nie może połączyć się z jakąś usługą, ten wiersz mówi, czy sieć jest zamknięta i na co jeszcze zezwolono. Zmienia się to w panelu, zobacz [Gdy coś jest odrzucane](sites.md#if-something-is-refused).

## Kod wyjścia

| Kod wyjścia | Co znaczy |
|---|---|
| 0 | Wszystko w porządku albo to, co nie działa, jest ukryte na pulpicie |
| 1 | Coś wymaga uwagi: jest któryś z problemów [z listy poniżej](#keys-of-problems), niezależnie od tego, czy wszystko inne udało się ustalić |
| 2 | Żaden problem nie jest znany, ale czegoś nie udało się ustalić. Albo polecenie zostało źle użyte |

W pierwszych minutach po starcie serwera kod może wynosić 2, bo nie wiadomo jeszcze, czy zegar jest ustawiony albo jakie aktualizacje czekają, lub dlatego, że panel wciąż sprawdza swoje pliki. Tak samo jest przy aktualizacji panelu i wtedy, gdy agent kończy pracę przed ponownym uruchomieniem. Niech więc system monitoringu zgłasza kod 2 dopiero wtedy, gdy utrzymuje się on na przykład przez dziesięć minut.

Nieudane zadanie crona witryny nie jest problemem serwera, tak samo jak na pulpicie. Polecenie z domeną tej witryny kończy się wtedy kodem 1. Nieudana kopia zapasowa pojedynczej witryny jest problemem w obu przypadkach. W raporcie o serwerze `names` w `backup-failed` zawiera miejsce, czyli `local` albo `remote`, lub witryny. Jeśli jest wśród nich miejsce, problem dotyczy tego miejsca: witryn wymienionych obok nie udało się tam zapisać, a w drugim miejscu mogą mieć dobrą kopię. Poziom `danger` dotyczy miejsca oraz witryn, które nie mają aktualnej kopii w żadnym miejscu. `last_success` i `failed` miejsca nie uwzględniają pojedynczych witryn. Każda witryna ma własne, a jej `last_success` liczy też kopię, która ma wszystko, co dało się zapisać, na przykład bez bazy danych utraconej przez MariaDB.

To, co tylko trwa, też nie jest powodem do alarmu, na przykład kopia, która powstaje długo, aktualizacja, która zatrzymuje usługę na kilka minut, albo witryna, która jest właśnie zmieniana: kod pozostaje 0, jeśli nie ma innych problemów. To, o czym w tym czasie nic nie da się powiedzieć, jest tylko w [JSON-ie](#for-other-programs), w polu `skipped`.

## Dla innych programów

Z `--json` to samo jest podane jako JSON:

```sh
sudo simple-panel status --json
```

| Pole | Co zawiera |
|---|---|
| `version` | 1. Zmienia się tylko wtedy, gdy trzeba by zmienić także program, który to czyta. Nowe pola mogą dojść w każdej chwili |
| `about` | `server` albo domena witryny |
| `time` | Kiedy to sprawdzono |
| `status` | `ok`, `attention` albo `unknown`, odpowiednio dla kodów wyjścia 0, 1 i 2 |
| `problems` | To, co wymaga uwagi: stały `key` z [listy poniżej](#keys-of-problems), poziom `level`, czyli `danger` (niebezpieczeństwo) albo `warning` (ostrzeżenie), witryna `site` albo pusty tekst, `names`, czyli czego to dotyczy, na przykład programu, dysku albo wierszy pliku, tytuł `title`, tekst `text`, polecenie `command` do wykonania na serwerze, jeśli jakieś pomaga, i `hidden`, czyli `true`, jeśli ktoś ukrył problem na [pulpicie](server.md#the-dashboard). Ukryty nie wpływa na `status` ani na kod wyjścia |
| `unknown` | Czego (`what`) nie udało się ustalić i o której witrynie (`site`), powód `reason` oraz `keys`: problemy, które mogą istnieć, choć nikt o nich nie wie. Jeśli któryś z nich był tam wcześniej, a teraz nie ma go w `problems`, to nie znaczy, że zniknął |
| `skipped` | To samo dla rzeczy, których nie sprawdzono, bo odpowiedź nic by teraz nie mówiła, na przykład czy działają programy witryny, gdy jej ustawienia są właśnie zmieniane albo witryna jest wyłączona. To żaden kłopot, więc nie wpływa na `status` ani na kod wyjścia. Program, który pamięta problemy z poprzedniej odpowiedzi, musi sprawdzić także te `keys`, zanim uzna któryś za rozwiązany. Uważaj na kopie zapasowe pojedynczej witryny: tutaj podaje ją `site`, a w `problems` jest ona jedną z `names` problemu `backup-failed` |
| `server` | Wersja i adres panelu, obciążenie, pamięć, dyski, usługi, aktualizacje, kopie zapasowe, wersje i zalecenia. Przy pytaniu o witrynę jest to `null` |
| `sites` | Wszystkie witryny albo ta, o którą pytasz |

Każdy tekst jest w jednym wierszu. Czas jest w UTC, na przykład `2026-12-26T22:10:00Z`, a rozmiary w bajtach. To, czego nie wiadomo, ma wartość `null` i nigdy nie jest pominięte. Tak samo to, czego nie ma, na przykład `php` witryny statycznej. Stan witryny, `state`, to `active` (aktywna), `disabled` (wyłączona), `working`, gdy jest właśnie zmieniana i więcej pól niż zwykle może mieć `null`, albo `attention` (wymaga uwagi). `missing` znaczy, że panel ma na liście witrynę, której nie ma już na serwerze: są wtedy tylko jej ustawienia i kopie zapasowe, a reszta to `null`. `damaged` znaczy, że nie ma już jej plików albo użytkownika systemowego. `differences` ma na liście wszystkich witryn wartość `null`, bo różnice są sprawdzane tylko dla pojedynczej witryny. W pierwszych minutach po instalacji liczba czekających aktualizacji to `null`, bo serwer jeszcze ich nie szukał.

Program, którego `state` to `unknown`, istnieje, ale nie da się powiedzieć, czy działa, czy jest wstrzymany.

`network` witryny zawiera `closed`, które przy otwartej ma wartość `false`, wyjątki `exceptions` jako teksty oraz `certain`. Są to ustawienia, które ma serwer. `certain` ma wartość `true`, jeśli sprawdzono, że tak jest naprawdę. Ma wartość `false`, jeśli potrzebnych do tego reguł nie ma na miejscu, jeśli nie wiadomo, czy są, albo jeśli pyta użytkownik witryny. Jeśli nie są znane nawet te ustawienia, na przykład gdy witryna jest właśnie zmieniana, całe `network` ma wartość `null`.

Poleceń programów i zadań crona tu nie ma, bo mogą zawierać hasła. Zadanie crona ma numer, który jest w adresie jego strony w panelu. Jego `result` to wynik ostatniego zapisanego uruchomienia: `succeeded` (wykonano), `failed` (nie udało się), `no result` (brak wyniku), `running` (w toku) albo `never` (nigdy). `certain` ma wartość `true`, jeśli od tego czasu żadne uruchomienie nie zostało pominięte. Ma wartość `false`, jeśli któregoś brakuje, a także wtedy, gdy nie da się tego powiedzieć, na przykład dlatego, że cron uruchomił się albo zadania zostały zapisane dopiero po porze, o której zadanie miało ruszyć. Zakładka **Cron** nie pokazuje wtedy zielonego słowa, a tekst polecenia mówi „a start since then may be missing”, czyli że od tego czasu mogło zabraknąć uruchomienia.

### Ile zajmuje witryna

`disk` mówi, ile witryna zajmuje na dysku: całość w `bytes`, czyli suma plików, baz danych, logów i Redisa. Serwer liczy to co noc i za każdym razem, gdy ktoś otworzy stronę panelu, która to pokazuje. `counted` mówi, kiedy to było. `at_least` znaczy, że czegoś nie udało się policzyć, na przykład dlatego, że witryna zamknęła dostęp do katalogu albo ostatnia próba liczenia się nie udała. Dla witryny, której jeszcze nie policzono, całe to pole ma wartość `null`.

`backup_bytes` to rozmiar witryny z jej bazami danych w ostatniej kopii zapasowej. Może być mniejszy, bo kopia nie zawiera logów, Redisa ani plików tymczasowych.

Dyski serwera też mają liczbę plików w `files` oraz informację, ile może ich być: dysk, na którym nie zmieści się już żaden plik, jest tak samo pełny jak dysk bez wolnego miejsca. Obie wartości to `null`, jeśli system plików nie ma stałego limitu.

## Konto, które może tylko sprawdzać

System monitoringu nie potrzebuje konta ze wszystkimi prawami. Te polecenia tworzą użytkownika `watch`, który jako root może wykonać powyższe polecenie i nic więcej. Wykonaj je na serwerze. W trzecim wstaw klucz publiczny systemu monitoringu zamiast `ssh-ed25519 AAAA`:

```sh
sudo useradd --system --home-dir /var/lib/watch --shell /bin/sh watch
sudo install -d -m 755 /var/lib/watch /var/lib/watch/.ssh
echo 'restrict,command="sudo simple-panel status --json" ssh-ed25519 AAAA' | sudo tee /var/lib/watch/.ssh/authorized_keys
echo 'watch ALL=(root) NOPASSWD: /usr/bin/simple-panel status, /usr/bin/simple-panel status --json' | sudo tee /etc/sudoers.d/simple-panel-watch
sudo chmod 440 /etc/sudoers.d/simple-panel-watch && sudo visudo -c
```

Przy każdym logowaniu ten klucz dostaje JSON i nic więcej, niezależnie od tego, o co prosi druga strona. Kod wyjścia też przychodzi przez SSH:

```sh
ssh watch@ADDRESS
```

Jeśli Twoja zapora wpuszcza do SSH tylko niektóre adresy, dopuść też adres systemu monitoringu, na przykład przez `sudo ufw allow from 192.0.2.9 to any port 22 proto tcp`. Strona **Zapora** zostawia port SSH instalatorowi.

Aby to cofnąć, wykonaj `sudo rm -r /var/lib/watch /etc/sudoers.d/simple-panel-watch && sudo userdel watch`. Jeśli `userdel` mówi, że jakiś proces nadal używa konta, ostatnie logowanie skończyło się dopiero przed kilkoma sekundami: za chwilę wykonaj `sudo userdel watch`. To konto i tak nie może już nic zrobić.

### Nagios i podobne systemy

W tych systemach 1 to ostrzeżenie, 2 stan krytyczny, a 3 stan nieznany. Ten skrypt podaje im właśnie to: stan krytyczny, jeśli któryś z problemów ma poziom `danger`, na przykład nie działa usługa albo agent panelu, ostrzeżenie przy innych problemach i stan nieznany, jeśli czegoś nie udało się ustalić. Zapisz go w systemie monitoringu, na przykład w pliku `/usr/local/lib/check-panel`:

```sh
#!/bin/sh
report=$(ssh watch@ADDRESS)
case $? in
0) echo "All is well"; exit 0 ;;
1) ;;
*) echo "Something could not be found out"; exit 3 ;;
esac
case $report in
*'"level": "danger"'*) echo "Something is wrong, see the dashboard"; exit 2 ;;
esac
echo "Something needs attention, see the dashboard"
exit 1
```

Jeśli `ssh` nie może połączyć się z serwerem, to też jest stan nieznany. Problem ukryty na pulpicie sam nie wywołuje alarmu, ale jeśli jest jeszcze inny, ukryty `danger` daje tu stan krytyczny.

## Klucze problemów

Tytuł problemu może się zmienić w nowej wersji panelu, jego klucz nie. `text` zależy od stanu: przy `disk-full` może wymieniać witrynę, która najbardziej urosła (a od 99% w `names` obok ścieżki jest też „/ is full”), a przy `nginx-config`, czy witryny działają do następnego uruchomienia nginx, czy też nginx już się zatrzymał i nikt nie może ich otworzyć.

| Klucz | Co znaczy |
|---|---|
| `panel-stopped` | Interfejs WWW panelu nie działa |
| `agent-stopped` | Agent, który zarządza serwerem, nie działa albo nie odpowiada |
| `nginx-config` | nginx nie może uruchomić się ponownie z obecnymi plikami |
| `service-down` | Usługa nie działa albo nie może dokończyć uruchamiania |
| `service-off` | Usługa nie działa, bo ktoś ją wyłączył |
| `service-disabled` | Usługa działa, ale nie uruchomi się ponownie razem z serwerem |
| `service-missing` | Usługa nie jest zainstalowana |
| `service-replaced` | Miejsce crona zajął inny pakiet |
| `service-old-program` | Usługa nadal działa w wersji sprzed aktualizacji |
| `network-rules` | Brakuje reguł, które określają, z czym witryny mogą łączyć się w sieci, są nieaktualne albo nie wiadomo, czy zamknięte witryny na nie czekają |
| `network-idle` | Witryny z zamkniętą siecią nie uruchamiają się |
| `network-loose` | Witryny z zamkniętą siecią mogłyby uruchomić się bez tych reguł |
| `network-waited` | Witryny z zamkniętą siecią nie uruchomiły się razem z serwerem |
| `disk-full` | Dysk jest prawie pełny |
| `reboot-needed` | Serwer wymaga ponownego uruchomienia z powodu aktualizacji |
| `clock` | Nic nie ustawia zegara serwera |
| `kernel-guard` | Jądro nie powstrzymuje witryn przed otwieraniem portów lub nietypowych rodzajów gniazd albo przed dostępem do gniazd innych witryn, moduł jednego z tych rodzajów jest nadal załadowany, witryna podsłuchuje, co uruchamia serwer, od startu serwera witryny działały bez tego wszystkiego albo konto człowieka ma ograniczenia przeznaczone tylko dla witryn |
| `ssh-exceptions` | SSH robi wyjątki dla niektórych połączeń |
| `ssh-old-config` | Ktoś zmienił pliki serwera SSH, a serwer jeszcze ich nie wczytał |
| `ssh-other-port` | To samo, ale w tych plikach jest inny port niż ten, na którym serwer nasłuchuje, albo nie da się tego ustalić |
| `ssh-config` | Serwer SSH nie może odczytać swojej konfiguracji |
| `ssh-down` | Nie działa żaden serwer SSH |
| `ssh-sites` | Nikt nie może zalogować się do witryn przez SSH, bo nie ma pewności, że serwer SSH oddziela je od siebie |
| `firewall-off` | Nie ma zapory albo jest wyłączona |
| `firewall-open` | Zapora wpuszcza wszystko, czego nie dotyczy żadna reguła |
| `backup-none` | Serwer nie tworzy kopii zapasowych |
| `backup-unscheduled` | Kopie zapasowe nie są zaplanowane |
| `backup-old` | Ostatnia kopia zapasowa w którymś miejscu jest za stara albo nigdy żadnej nie było |
| `backup-failed` | Ostatnia kopia zapasowa w którymś miejscu albo kopia pojedynczych witryn się nie udała |
| `backup-damaged` | Ostatnie sprawdzenie któregoś miejsca wykryło problem |
| `backup-not-expiring` | W którymś miejscu nie są usuwane stare kopie zapasowe |
| `backup-no-remote` | Kopie zapasowe są tylko na tym serwerze |
| `certificate-missing` | Brakuje certyfikatu albo nie można go odczytać |
| `certificate-expired` | Certyfikat wygasł |
| `certificate-ends` | Certyfikat wkrótce się kończy, a powinien był już się odnowić |
| `certificate-not-real` | Witryna nadal czeka na swój certyfikat z Let's Encrypt |
| `site-missing` | Witryny nie ma już na serwerze |
| `site-damaged` | Nie ma już plików albo użytkownika systemowego witryny |
| `site-unfinished` | Utworzenie, ostatnia zmiana, usunięcie albo przywracanie witryny zostało przerwane |
| `site-unknown` | Nie można odczytać zapisu o witrynie na serwerze |
| `site-failed` | Ostatnia zmiana witryny się nie udała albo została przerwana |
| `site-differs` | Witryna nie jest taka, jak zostawił ją panel |
| `site-attention` | Coś innego w witrynie wymaga uwagi |
| `php-old` | Witryna działa na wersji PHP po końcu wsparcia (End of life) |
| `cron-failed` | Ostatnie uruchomienie zadania crona się nie udało |
| `cron-stopped` | Żadne zadanie crona witryny nie uruchamia się o swojej porze, systemd zgłasza problem z którymś z nich albo któreś miało się uruchomić, a nie ma zapisu żadnego uruchomienia |
| `redis-down` | Redis witryny nie działa |
| `redis-full` | Redis witryny nie przyjmuje nowych danych |
| `redis-almost` | Redis witryny, który nie może niczego stracić, jest prawie pełny |
| `redis-differs` | Redisa witryny brakuje, nie został usunięty albo ma inne ustawienia niż w panelu |
| `program-broken` | Program kończy się błędem zaraz po każdym uruchomieniu albo nie daje się uruchomić |
| `program-stopped` | Program nie działa, choć powinien |
| `program-paused` | Witryna wstrzymała program |
| `program-differs` | Programu brakuje, nie został usunięty, panel go nie zna albo ma inne ustawienia niż w panelu |
| `files-outdated` | Pliki panelu nadal pochodzą z wcześniejszej wersji |
| `files-changed` | Ktoś zmienił ręcznie pliki panelu |
| `files-attention` | Coś innego jest nie tak z plikami panelu |
| `email-pending` | Let's Encrypt może nadal mieć poprzedni adres e-mail |
| `notify-failed` | Maile o problemach nie są wysyłane |
| `notify-stopped` | Nic nie sprawdza, czy są problemy, o których trzeba wysłać maila |
| `updates-unknown` | Nie wiadomo, jakie aktualizacje czekają |
| `updates-off` | Aktualizacje nie instalują się same |
| `updates-overdue` | Aktualizacje bezpieczeństwa Debiana czekają od kilku dni |
| `updates-held` | Są wstrzymane aktualizacje |
| `updates-failed` | Ostatnia instalacja aktualizacji się nie udała |
| `packages-broken` | Pakiety są zainstalowane tylko częściowo albo do siebie nie pasują |
| `packages-stuck` | Skrypt pakietu działa od dłuższego czasu |
| `repository` | Nie można odczytać listy repozytorium albo odnowić jego klucza |
| `repository-changed` | Repozytorium zostało zmienione na serwerze |
| `repository-key` | Kończy się klucz repozytorium |
| `updates-not-seen` | Serwer od kilku dni nie sprawdzał, czy są aktualizacje |

Jeden klucz może wystąpić kilka razy, na przykład dla każdej witryny, której certyfikat się kończy.
