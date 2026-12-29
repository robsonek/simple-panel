# Programy, które działają cały czas

Witryna z PHP może mieć programy, które działają cały czas, na przykład workera, który wykonuje zadania z kolejki. Serwer je uruchamia, uruchamia ponownie, gdy się zakończą, i daje im nowy kod po wdrożeniu. Polecenie, które ma działać tylko co jakiś czas, to [zadanie crona](cron.md).

Program działa jako użytkownik witryny i może to samo, co jej zadanie crona. Nie może wybrać portu, na którym nasłuchuje, więc nie może być osobnym serwerem WWW. Jeśli ma udostępniać coś PHP tej witryny, niech nasłuchuje na gnieździe, które jest plikiem w katalogu witryny.

## Dodawanie programu

1. Otwórz witrynę i przejdź do zakładki **Programy**.
2. Rozwiń **Dodaj program**. Dla Laravela wybierz **Wypełnij formularz dla Horizon** albo **Wypełnij formularz dla workera kolejki**. Dla wszystkiego innego wpisz nazwę i polecenie.
3. Wybierz **Dalej** i potwierdź to kodem uwierzytelniającym.
4. Wróć do zakładki. Po chwili program ma stan „Działa”. **Pokaż** prowadzi do jego strony, na której jest to, co wypisuje, i jego ustawienia.

Przycisk tylko wypełnia formularz. Program możesz obejrzeć, w razie potrzeby zmienić, i potwierdzasz go tak jak każdy inny.

Polecenie to jeden wiersz, który `bash` wykonuje w katalogu witryny. `php` to wersja PHP tej witryny. Polecenie musi działać bez przerwy: program, który przenosi się w tło, wygląda tak, jakby się zakończył. Nie wpisuj w nim haseł, bo widzą je wszyscy administratorzy, a logi panelu je zachowują.

Witryna może mieć 10 programów. Dzielą one jej pamięć z PHP, zadaniami crona i [Redisem](redis.md).

## Nowy kod

Program czyta swój kod raz, przy uruchomieniu. Po zmianie kodu musi uruchomić się ponownie:

- **Po wdrożeniu:** na końcu wykonuje się `simple-panel site reload`, które uruchamia ponownie także programy witryny, zobacz [Wdrożenia](deployment.md#why-the-reload-comes-last).
- **Ręcznie:** wykonaj `simple-panel site reload` w sesji SSH albo `simple-panel program restart` z nazwą, jeśli chodzi o jeden program, albo wybierz **Uruchom ponownie** na stronie programu. Jeśli program właśnie pracuje, panel najpierw pyta i mówi, ile czasu ma on na dokończenie.

Aktualizacja PHP i zmiana wersji PHP witryny też uruchamiają programy ponownie.

Aktualizacja panelu nie rusza działających programów. Jeśli zmienia sandbox, w którym działają programy, nowe ograniczenia obowiązują program od jego następnego uruchomienia. Aby obowiązywały od razu, wybierz **Uruchom ponownie** na stronie programu: najpierw dokończy on bieżące zadanie.

### Program, którego wdrożenia nie ruszają

Ta część dotyczy programu, który nie ma nic wspólnego z kodem Twojego projektu, na przykład takiego, który utrzymuje połączenie z komunikatorem. Odznacz **Uruchamiaj ponownie, gdy pojawi się nowy kod** w formularzu nowego programu albo w części **Ustawienia** na stronie istniejącego. Wtedy ani `simple-panel site reload`, ani aktualizacja PHP, ani zmiana wersji PHP nie uruchamia programu ponownie. Odznaczenie nie wymaga kodu uwierzytelniającego, a program działa w tym czasie dalej.

Program używa potem tego, co wczytał, dopóki ktoś nie uruchomi go ponownie, także wtedy, gdy aktualizacja PHP albo serwera załatała w tym lukę bezpieczeństwa. Dlatego co jakiś czas uruchom go ponownie na jego stronie albo poleceniem `simple-panel program restart`. Uruchamia się on też ponownie razem z serwerem, po awarii i po zmianie polecenia. Dla Horizon i workera kolejki zostaw to pole zaznaczone, bo inaczej będą pracować ze starym kodem.

## Wstrzymywanie programu z witryny

Ta część dotyczy wdrożeń i skryptów Twojego projektu, podczas których program nie może pracować, na przykład dlatego, że zmieniają tabele, których on używa. Użytkownik witryny może to zrobić sam: w sesji SSH, w zadaniu crona, w PHP albo w innym programie:

```sh
simple-panel program list
simple-panel program stop queue
simple-panel program start queue
simple-panel program restart queue
```

- **`list`** pokazuje programy witryny i ich stan.
- **`stop`** każe programowi dokończyć to, co robi, czeka na to i kończy się, gdy program się zakończy.
- **`start`** uruchamia go znowu, z plikami, które są wtedy na miejscu. W skrypcie, który nie wie, czy program jest wstrzymany, napisz `simple-panel program start --if-paused queue`: jeśli program nie jest wstrzymany, jest wyłączony albo nie istnieje, polecenie nic nie robi i nie zgłasza błędu.
- **`restart`** robi jedno i drugie, dla jednego programu. Działa też dla takiego, którego wdrożenia nie ruszają.

Pełny przykład to [Wdrożenie, które musi zatrzymać kolejkę](deployment.md#a-deployment-that-has-to-stop-the-queue). Jako administrator dodaj na początku `sudo`, a przed nazwą programu domenę, na przykład `sudo simple-panel program stop example.com queue`.

Co warto o tym wiedzieć:

- **Praca nie ma limitu czasu.** `stop` i `restart` czekają tak długo, jak trzeba, i mówią o tym. Jeśli przerwiesz je przez Ctrl-C, program i tak dokończy pracę. Po `stop` nie będzie potem działać, a po `restart` uruchomi się ponownie. Tylko jeśli przerwiesz `restart` w ciągu pierwszych dwóch sekund, może się jeszcze nie zacząć i wtedy nic się nie stanie.
- **Wstrzymanie trwa, dopóki ktoś go nie zakończy,** także mimo `simple-panel site reload`, zmiany polecenia, ponownego uruchomienia serwera i aktualizacji panelu. Skrypt, który je zaczyna, musi więc je też zakończyć, również wtedy, gdy coś po drodze się nie uda.
- **Panel to pokazuje:** program ma stan „Wstrzymany”, a na pulpicie i na zakładce Przegląd witryny jest ostrzeżenie. **Uruchom ponownie** na jego stronie kończy wstrzymanie i uruchamia program. To wymaga kodu, bo wdrożenie może jeszcze trwać.
- **To, co włączasz w panelu, nie jest wstrzymane,** nawet jeśli było wstrzymane przed wyłączeniem.

Jeśli któreś z tych poleceń mówi, że program został uruchomiony przed aktualizacją panelu, wykonaj raz `simple-panel site reload`. Dotyczy to programów, które działają nieprzerwanie od wersji panelu starszej niż 0.4.

## Kończenie pracy

Ponowne uruchomienie nie przerywa od razu żadnego zadania z kolejki. Program dostaje polecenie, żeby się zakończyć, ale może dokończyć to, co robi, a potem uruchamia się ponownie z nowymi plikami. W tym czasie panel pokazuje „Kończy pracę” i do kiedy najpóźniej to potrwa. Nic na to nie czeka: wdrożenie kończy się od razu, a po kilku wdrożeniach z rzędu program uruchamia się raz, z najnowszym kodem.

Ile to może potrwać, określa pole **Czas na dokończenie pracy (minuty)**. Domyślnie jest to 10, a najwyżej 180. Wpisz więcej, niż potrzebuje Twoje najdłuższe zadanie. To, czego program do tego czasu nie skończy, zostanie przerwane. Program, który już kończy pracę, zachowuje czas, który ma: inny, zapisany w tym momencie, obowiązuje dopiero od następnego razu. Zmień go więc przed wdrożeniem albo ponownym uruchomieniem.

Ile czasu ma program, zależy od tego, co się dzieje:

| Co się dzieje | Czas na bieżącą pracę |
|---|---|
| **Uruchom ponownie**, `simple-panel site reload`, zmiana polecenia, wyłączenie | czas ustawiony dla programu |
| Serwer uruchamia się ponownie | najwyżej 10 minut |
| Program jest usuwany albo witryna jest wyłączana, przywracana lub usuwana | 30 sekund |
| `simple-panel program stop` lub `restart` | bez limitu, dopóki nie zdarzy się coś z powyższych |

Jeśli więc chcesz usunąć program, który pracuje, najpierw go wyłącz, a usuń dopiero wtedy, gdy ma stan „Wyłączony”.

W trakcie zadania może jednak zniknąć połączenie z bazą danych: aktualizacja MariaDB uruchamia ją ponownie, co trwa kilka sekund. Zadanie musi sobie z tym radzić, na przykład przez ponowienie próby.

### Które polecenia to potrafią

Program musi się prawidłowo zakończyć, gdy dostanie sygnał `SIGTERM`. `queue:work` i Horizon to robią. Program, który nie reaguje na ten sygnał w żaden sposób, kończy się od razu, w środku pracy.

Nie ma znaczenia, jak polecenie uruchamia program. Po `cd current &&`, gdy za nim są dalsze polecenia, w pętli, w potoku albo z `flock`, sygnał i tak trafia do programu, a nie do powłoki wokół niego. To, co w poleceniu jest dalej, już się wtedy nie wykona. Tylko polecenie z własnym `trap` dla `TERM` musi samo przekazać sygnał programowi. Inaczej program pracuje dalej, aż skończy się jego czas, i zostaje przerwany.

Jeśli Twój program to skrypt `bash` z takim `trap`, usuń ten `trap` i uruchom właściwy program w ostatnim wierszu skryptu przez `exec` albo uruchamiaj skrypt przez `sh` zamiast `bash`, o ile nie potrzebuje niczego, co ma tylko `bash`. Sam `bash` może zgubić sygnał, który przyjdzie tuż przed `$(...)`, a wtedy skrypt pracuje dalej, aż skończy się jego czas.

## Co oznaczają stany

Jeśli pasuje kilka naraz, najgorszy jest pierwszy, a obok niego jest to, jak program działa, na przykład „Inne ustawienia, Działa”.

- **„Działa”:** wszystko jest w porządku. Wiersz poniżej mówi, czy program zakończył się sam albo z błędem, licząc od uruchomienia serwera albo od chwili, gdy ktoś uruchomił go w panelu ponownie lub zmienił.
- **„Uruchomiony ponownie”:** przed chwilą sam się zakończył i znowu działa. Zobacz „Za chwilę uruchomi się ponownie”.
- **„Działa znowu po błędzie” albo „Kończył się błędem”:** w ciągu ostatniej godziny zakończył się błędem raz albo ma na koncie kilka błędów, które mogą być równie świeże: serwer wie tylko, kiedy program zakończył się ostatnio, także jeśli było to bez błędu. Jeśli ta liczba rośnie, sprawdź, co program wypisał: prowadzi do tego **Pokaż**.
- **„Kończy pracę”:** zobacz wyżej.
- **„Za chwilę uruchomi się ponownie”:** zakończył się. Program, który co jakiś czas sam się kończy, na przykład `queue:work --max-time=3600`, ma ten stan przez sekundę. Jeśli kończy się zaraz po każdym uruchomieniu, przerwy wydłużają się do minuty: nie ma wtedy nic do zrobienia albo nie jest programem, który działa cały czas.
- **„Nie daje się uruchomić”:** co najmniej trzy razy z rzędu zakończył się błędem zaraz po uruchomieniu albo serwer w ogóle nie może go uruchomić. Mówią o tym też zakładka Przegląd i pulpit. Serwer próbuje dalej raz na minutę, więc program wróci sam, gdy zniknie przyczyna.
- **„Wstrzymany”:** witryna zatrzymała go poleceniem `simple-panel program stop`, zobacz [Wstrzymywanie programu z witryny](#pausing-a-program-from-the-site). Jeśli nie trwa żadne wdrożenie, ktoś zapomniał uruchomić go znowu i jego praca stoi. **Uruchom ponownie** to kończy.
- **„Teraz nie wiadomo”:** program jest, ale panel nie może stwierdzić, czy pracuje, czy jest wstrzymany, bo nie da się odczytać tego, co witryna o tym zapisała. Zwykle mija to po chwili. Jeśli nie minie, wybierz **Uruchom ponownie**.
- **„Wyłączony”:** program jest wyłączony w panelu albo wyłączona jest cała witryna.
- **„Nie działa”:** ktoś zatrzymał go na serwerze. **Uruchom ponownie** przywraca go do działania.
- **„Zatrzymany na czas przywracania”:** witryna jest właśnie [przywracana](backups.md#restoring-a-site) albo jej przywracanie zostało przerwane. Program uruchomi się znowu sam, gdy to się zakończy albo zostanie cofnięte.
- **„Nieusunięty”:** miał zostać usunięty, ale to się nie udało i może nadal działać. Usuń go ponownie.
- **„Zmiana w toku”, „Usuwanie” albo „Nie wiadomo”:** operacja jeszcze trwa albo witryna została przywrócona i jej ustawień jeszcze nie ma.
- **„Inne ustawienia”, „Zmiana niedokończona” albo „Nie ma na serwerze”:** zobacz [Gdy panel i serwer się różnią](#if-the-panel-and-the-server-differ).

## Co wypisał program

Część **Co wypisał program** na jego stronie pokazuje koniec tego, co wypisał, i odświeża się co 5 sekund. Serwer trzyma ostatnie 10–20 MB w pliku, który podaje ta strona. Możesz go przeczytać przez [SFTP](ssh.md), także wcześniejszą część, której nazwa kończy się na `.1`. Nie ma go w kopiach zapasowych.

## Zmienianie i usuwanie

- **Zmiana polecenia:** potrzebny jest kod uwierzytelniający, tak jak do wszystkiego innego tutaj, co uruchamia polecenie, które teraz nie działa. Program, który teraz działa, najpierw dokończy pracę. Gdy program działa, **Uruchom ponownie** tylko pyta, czy na pewno. Gdy nie daje się uruchomić, zaraz się uruchomi albo już kończy pracę, dzieje się to od razu.
- **Zmiana czasu na dokończenie pracy:** kod nie jest potrzebny, a program nie uruchamia się ponownie. Jeśli program właśnie kończy pracę, nowy czas obowiązuje dopiero od następnego razu.
- **Zmiana pola Uruchamiaj ponownie, gdy pojawi się nowy kod:** kod też nie jest potrzebny, a program działa dalej.
- **Gdy odznaczysz Włączony,** program dokończy pracę i pozostanie wyłączony.
- **Usuń** zatrzymuje program i usuwa go razem z logiem. To też wymaga kodu.

Jest jeden wyjątek. To, co stosuje ustawienia całej witryny, na przykład **Zastosuj ponownie ustawienia** na zakładce Przegląd albo zmiana na zakładce **PHP**, nie pyta o kod z powodu programów. Uruchamia jednak także program, który ktoś zatrzymał na serwerze, i dokańcza przerwaną zmianę programu. Zawsze jest to polecenie, które zostało już wcześniej potwierdzone.

Nazwy nie można zmienić. Dodaj program pod inną nazwą i usuń poprzedni.

## Gdy panel i serwer się różnią

Zmiana może się nie udać, a ktoś może przywrócić na serwerze starszą kopię zapasową. Zakładka mówi wtedy, czym programy na serwerze się różnią, a ich ustawienia nie zmieniają się same. Działa to, co jest na serwerze. **Zastosuj ponownie wszystkie programy** ustawia na serwerze to, co jest w panelu, a pytanie przed tym mówi, co się zmieni i które polecenia się uruchomią. To, co zapisujesz na stronie jednego programu, dotyczy tylko jego. Ale usunięcie, które się nie udało, jest ponawiane przy każdej zmianie.

Inaczej jest ze zmianą albo usunięciem, które serwer zaczął i które zostało przerwane, na przykład przez brak prądu: serwer dokończy je sam, przy następnym uruchomieniu albo w ciągu sześciu godzin.

Programy w części **Tylko na serwerze** działają dalej, ale panel ich nie zna, na przykład dlatego, że zainstalowano go od nowa. Na stronie każdego z nich jest przycisk **Przejmij** i można go tam usunąć.

## Kopie zapasowe

Programy są w [kopiach zapasowych](backups.md) witryny razem z poleceniami. Po przywróceniu usuniętej witryny znowu działają. Witryny z programami nie można zmienić w taką bez PHP, dopóki ich nie usuniesz.

## Na serwerze

Każdy program to usługa systemd o nazwie `sp-program-USER-NAME.service`, gdzie `USER` to użytkownik witryny, a `NAME` to nazwa programu. Nie potrzebuje panelu: działa dalej, gdy panel jest zatrzymany, aktualizowany albo usunięty. Aby obejrzeć te usługi jako administrator:

```sh
systemctl list-units 'sp-program-*'
```

Jeśli uruchamiasz tam program ponownie samodzielnie, użyj tej opcji. Bez niej aktualizacja MariaDB musi czekać, aż program dokończy pracę:

```sh
sudo systemctl restart --no-block --job-mode=ignore-dependencies sp-program-USER-NAME.service
```

## Gdy coś nie działa

- **„Nie daje się uruchomić” i „z kodem wyjścia 127”:** nie znaleziono polecenia. Sprawdź, czy jest dobrze zapisane.
- **„Nie daje się uruchomić”, a program wypisał nazwę pliku, którego nie ma:** polecenie wykonuje się w katalogu witryny, a nie projektu. W Laravelu `artisan` jest w `current`.
- **„Nie daje się uruchomić”, z uwagą, że serwer nie może go uruchomić:** witryna wyczerpała swój limit procesów albo pamięci. Program zadziała znowu, gdy będzie ich dość.
- **„sygnałem SIGKILL”:** program zajął za dużo pamięci. Dzielą ją wszystkie programy, PHP, zadania crona i Redis witryny.
- **Nadal robi to, co stary kod:** jeszcze nie uruchomił się ponownie. Jego strona mówi, od kiedy działa. Wykonaj `simple-panel site reload`. Jeśli to polecenie go nie wymienia, na jego stronie nie jest zaznaczone **Uruchamiaj ponownie, gdy pojawi się nowy kod**.
- **Nic nie robi, a panel nie pokazuje błędu:** być może witryna go wstrzymała. Mówi o tym jego strona, a także `simple-panel program list` w sesji SSH.
- **Zadanie z kolejki wykonuje się dwa razy albo zostaje przerwane po minucie:** to ustawienie projektu, zobacz [Zadania, które trwają długo](laravel.md#jobs-that-take-long).
- **Program i zadanie crona robią to samo:** zakładka mówi o tym, jeśli oba obsługują kolejkę Laravela. Gdy program już działa, [wyłącz zadanie crona i usuń je, gdy skończy](laravel.md#if-a-cron-job-does-the-queue-so-far).
