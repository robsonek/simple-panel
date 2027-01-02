# Redis

Redis trzyma dane w pamięci serwera, a to jest szybsze niż pliki czy baza danych. Witryna z PHP może w nim mieć pamięć podręczną (cache), kolejkę i sesje. Żadna witryna go nie wymaga: bez niego działa tak jak dotąd, a na serwerze, na którym nie ma go żadna witryna, nic z niego nie jest zainstalowane.

Każdy Redis należy do jednej witryny. Nie ma do niego dostępu żadna inna witryna ani nikt z zewnątrz, bo nie nasłuchuje on na żadnym porcie.

## Dodawanie Redisa

1. Otwórz witrynę i przejdź do zakładki **Redis**.
2. W części **Dodaj Redisa** wpisz ilość pamięci i wybierz, co ma się stać, **Gdy się zapełni**. Do pamięci podręcznej jedno i drugie jest dobre tak, jak proponuje panel. Wybierz **Dodaj**. Pierwszy Redis na serwerze instaluje też sam program, co trwa minutę lub dwie.
3. Wróć do zakładki. W części **Użycie w witrynie** rozwiń wiersz ze swoją aplikacją. Są tam wiersze do jej ustawień i przycisk, który je kopiuje. Nad nimi może być ostrzeżenie. Przeczytaj je najpierw.

Co robią te wiersze, opisują strony o [Laravelu](laravel.md#a-cache-a-queue-and-sessions-in-redis) i [WordPressie](wordpress.md#a-faster-site-with-redis). Każdy inny program potrzebuje tylko gniazda, które też tam jest: wpisuje się je w miejsce hosta, port to 0, a hasła nie ma.

## Jeden czy dwa

Od wyboru w polu **Gdy się zapełni** zależy, do czego Redis się nadaje:

| | **Usuwaj dane najdawniej używane** | **Odrzucaj nowe dane** |
|---|---|---|
| Do czego | pamięć podręczna | kolejka i sesje |
| Gdy się zapełni | stare wpisy ustępują miejsca nowym | nie przyjmuje niczego nowego, a strony, które dodają zadanie do kolejki albo używają sesji, pokazują błąd |
| Po awarii serwera | mogą przepaść dane z ostatnich minut | przepadają najwyżej dane z ostatniej sekundy |

Jeden Redis nie nadaje się do obu rzeczy. Jeśli witryna ma pamięć podręczną i kolejkę w tym samym, to albo zadania i sesje znikają, gdy zabraknie pamięci, albo duża pamięć podręczna nie wpuszcza nowych zadań. Dlatego witryna, która potrzebuje obu, ma dwa Redisy, o nazwach main i second. WordPress potrzebuje tylko jednego, na pamięć podręczną.

Ilość pamięci i ten wybór możesz zmienić w każdej chwili: rozwiń ustawienia Redisa i wybierz **Zapisz**. Dane zostają. Po zmniejszeniu pamięci Redis do pamięci podręcznej usuwa to, co się już nie mieści. Redis, który odrzuca nowe dane, nie przyjmie limitu mniejszego niż to, co zajmują jego dane, a zanim zacznie dane usuwać, panel pyta, czy na pewno, i prosi o kod, bo mogą przepaść zadania i sesje. Jeśli zmniejszasz przy tym pamięć, to, co się już nie mieści, znika od razu, i pytanie o tym mówi. Ile jest zajęte, mówi zakładka.

## Ile pamięci

Proponowane 256 MB to dobry początek dla pamięci podręcznej. Redis zajmuje tylko tyle, ile potrzebują jego dane. Każdemu możesz dać najwyżej połowę pamięci serwera. Redis, PHP, zadania crona, programy i PostgreSQL jednej witryny mogą razem zająć 75% pamięci, zobacz [Limity witryny](php.md#limits-of-a-site).

Pełna pamięć podręczna to nic złego: zakładka mówi wtedy, ile wpisów zostało usuniętych. Jeśli ta liczba szybko rośnie, więcej pamięci przyspieszy witrynę. Gdy Redis odrzuca nowe dane, panel ostrzega od 85%: na zakładce słowami „Prawie pełny”, na zakładce Przegląd i na pulpicie. Daj mu wtedy więcej pamięci albo sprawdź, dlaczego czeka tak dużo zadań.

## Co oznaczają stany

- **„Działa”:** wszystko jest w porządku, także wtedy, gdy pamięć podręczna jest pełna i usuwa stare wpisy.
- **„Prawie pełny”:** zobacz [Ile pamięci](#how-much-memory).
- **„Nie przyjmuje nowych danych”:** jest pełny albo nie może zapisywać na dysku. Dopóki to się nie zmieni, strony, które dodają zadanie do kolejki albo używają sesji, pokazują błąd. Na górze zakładki jest napisane, co zrobić.
- **„Coś jest nie tak”:** działa, ale ostatni zapis kopii jego danych na dysk się nie udał, zobacz [Gdy coś nie działa](#if-something-does-not-work).
- **„Inne ustawienia”:** działa, ale nie z tymi ustawieniami, które są w panelu, albo witryna sama je zmieniła. Wiersz mówi, jak jest na serwerze.
- **„Zmiana w toku”, „Usuwanie” albo „Nie wiadomo”:** operacja jeszcze trwa albo witryna została przywrócona i jej ustawień jeszcze nie ma. Strona pokaże, kiedy to się zakończy.
- **„Uruchamia się”:** wczytuje swoje dane, co trwa dłużej, gdy jest ich dużo.
- **„Działa, ale nie odpowiada”:** jest uruchomiony, ale panel nie może stwierdzić, w jakim jest stanie. Przyczyną może być długi skrypt witryny. Załaduj stronę ponownie za chwilę.
- **„Nie działa”, „Nieskonfigurowany” albo „Nie ma na serwerze”:** witryna nie ma dostępu do tego, co w nim trzyma. Na górze zakładki jest napisane, co zrobić.
- **„Nieusunięty”:** miał zostać usunięty, ale to się nie udało, więc nadal jest razem z danymi. Następna zmiana na tej zakładce spróbuje usunąć go ponownie.

Redis w części **Tylko na serwerze** działa dalej, ale panel go nie zna, na przykład dlatego, że panel zainstalowano od nowa. **Przejmij** dodaje go do listy razem z danymi.

## Aktualizacje

Redis pochodzi z [packages.redis.io](https://packages.redis.io) i aktualizuje się sam, tak jak wszystko inne, zobacz [Aktualizacje](server.md#updates). Każdy Redis jest przy tym uruchamiany ponownie, jeden po drugim. Witryna nie ma wtedy do niego dostępu przez około sekundę, a dłużej, jeśli ma on dużo danych do wczytania. Potem znowu ma je wszystkie.

## Kopie zapasowe i przywracanie

**Danych Redisa nie ma w żadnej kopii zapasowej,** są tylko jego ustawienia. Pamięć podręczna sama się zapełni, ale czekających zadań i sesji nie da się odzyskać. Jeśli czekające zadania mają przetrwać utratę serwera, trzymaj kolejkę w bazie danych, która jest w każdej kopii: w Laravelu to `QUEUE_CONNECTION=database`. Wracają wtedy takie, jakie były w chwili robienia kopii, więc zadania wykonane później wykonają się jeszcze raz i mogą na przykład drugi raz wysłać maila.

- **Przywrócenie baz danych witryny opróżnia jej Redisa.** Zadania i sesje nowsze niż bazy nie pasowałyby do nich.
- **Przywrócenie samych plików niczego w nim nie zmienia.**
- **Usunięta witryna wraca z pustym Redisem,** także na innym serwerze.

## Usuwanie

Najpierw usuń jego wiersze z ustawień witryny, bo inaczej będzie pokazywać błędy. Jak to zrobić, opisują strony o [Laravelu](laravel.md#without-redis-again) i [WordPressie](wordpress.md#a-faster-site-with-redis). [Programy](programs.md), które go używają, na przykład Horizon, też muszą przestać z niego korzystać. Potem wybierz **Usuń** na zakładce i potwierdź to kodem. Wszystkie dane w nim znikają na zawsze.

Wyłączona witryna zachowuje swojego Redisa. Witryny z Redisem nie można zmienić w taką bez PHP, dopóki go nie usuniesz.

## Zaglądanie do środka

Zaloguj się do witryny [przez SSH](ssh.md) i użyj `redis-cli` z gniazdem, które jest na zakładce w części **Użycie w witrynie**, a dla Redisa, który jest tylko na serwerze, w jego wierszu. Wpisz to gniazdo w miejsce `SOCKET`. Pierwsze polecenie pokazuje stan Redisa, a drugie usuwa z niego wszystko, na przykład starą pamięć podręczną:

```sh
redis-cli -s SOCKET INFO
redis-cli -s SOCKET FLUSHALL
```

To, co witryna ustawi tam przez `CONFIG SET`, obowiązuje do następnego uruchomienia Redisa. Zakładka o tym mówi, a **Zapisz** od razu przywraca Twoje ustawienia.

## Własny Redis

Pakiet Redisa ma własną usługę, `redis-server`, która nasłuchuje na `127.0.0.1:6379`, gdzie dostęp do niej miałaby każda witryna. Dlatego panel blokuje jej uruchamianie (`mask` w systemd), a jeśli ktoś ją uruchomi, znowu ją blokuje i zatrzymuje. Jeśli potrzebujesz Redisa do czegoś, co nie jest witryną, utwórz dla niego usługę pod inną nazwą, daj jej osobnego użytkownika i gniazdo, które może otworzyć tylko on, albo hasło.

## Gdy coś nie działa

- **Operacja mówi, że Redis jest już na serwerze:** ktoś zainstalował go bez panelu, a panel takiego nie rusza. Dopóki jest zainstalowany, żadna witryna nie może mieć Redisa z panelu. Jeśli nikt go nie potrzebuje, usuń go z serwera i wybierz **Zastosuj ponownie** na zakładce. Jeśli ma zostać, wybierz **Usuń** na zakładce, bo inaczej panel będzie dalej mówić, że brakuje Redisa witryny.
- **Operacja mówi, że nie można użyć jego repozytorium pakietów:** serwer nie może połączyć się z packages.redis.io. Nic nie zostało zainstalowane. Poczekaj i wybierz **Zastosuj ponownie** na zakładce.
- **„Connection refused” albo „No such file or directory” w logu witryny:** Redis nie działa albo w ustawieniach jest inne gniazdo niż na zakładce. Zakładka mówi, czy Redis działa, i podaje polecenie, które pokazuje, dlaczego nie.
- **„OOM command not allowed when used memory > 'maxmemory'”:** Redis, który odrzuca nowe dane, jest pełny. Daj mu więcej pamięci.
- **„called without any password configured”:** w ustawieniach witryny jest hasło do wcześniejszego Redisa. Usuń je: ten nie ma hasła.
- **Zakładka mówi, że Redis na serwerze jest inny niż w panelu:** zmiana się nie udała albo ktoś przywrócił na serwerze starszą kopię zapasową. Samo nic się nie zmieni. **Zastosuj ponownie** daje mu ustawienia z panelu, a pytanie przed tym mówi, co się zmieni. Jeśli mogą przy tym przepaść zadania i sesje, wymaga to kodu. Możesz też zapisać inne.
- **Zakładka mówi, że ostatni zapis kopii danych na dysk się nie udał:** jeśli dysk jest pełny, zwolnij na nim miejsce. W przeciwnym razie wykonaj `sudo simple-panel setup`: to polecenie [ustawia też to, czego Redis do tego potrzebuje](server.md#what-the-setup-sets).
