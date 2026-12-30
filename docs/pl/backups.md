# Kopie zapasowe

SimplePanel od początku raz dziennie robi kopię zapasową każdej witryny. Na tej stronie przeczytasz, co jest w kopii, jak trzymać kopie poza serwerem i jak odzyskać witryny. **Jeśli właśnie coś przepadło, przejdź do strony [Odzyskiwanie](recovery.md).**

Zaraz po instalacji warto zrobić dwie rzeczy:

1. Przechowuj **klucz odzyskiwania** gdzie indziej niż na serwerze, na przykład w menedżerze haseł. Instalator pokazuje go na końcu. Bez niego nikt nie odczyta kopii, nawet Ty.
2. Dodaj **zdalne miejsce** poleceniem `sudo simple-panel backup setup`. Kopie na samym serwerze pomagają po pomyłce, ale nie wtedy, gdy zepsuje się dysk albo ktoś przejmie serwer.

## Co jest w kopii

Każda witryna ma własne kopie, więc możesz przywrócić jedną, nie ruszając pozostałych. W kopii są:

- wszystkie pliki z `/var/www/DOMAIN`, także ukryte, oraz dowiązania;
- każda baza danych witryny z tabelami, widokami, wyzwalaczami, procedurami, funkcjami i zdarzeniami, w stanie z jednej chwili;
- ustawienia witryny: domena, inne nazwy, to, czy odwiedzający są przekierowywani na główną domenę, wersja i limity PHP, adres docelowy proxy i to, czy jego certyfikat jest sprawdzany, przekierowania, hasła dla odwiedzających (jako skróty, czyli hashe), zablokowane adresy, to, czy może się łączyć tylko Cloudflare, HTTP/3, nazwy rozszerzeń dodanych do jej wersji PHP, ustawienia jej Redisa, zadania crona, programy i klucze SSH;
- certyfikat wgrany przez Ciebie albo wydany przez Let's Encrypt, razem z kluczem;
- skróty haseł do baz danych, dzięki czemu hasło z konfiguracji Twojej aplikacji działa także po przywróceniu.

Przy każdej kopii całości panel zapisuje też sam siebie: swoją bazę danych, `/etc/simple-panel` i Twoje własne dyrektywy nginx z `/etc/nginx/simple-panel.d`. Możesz do nich zajrzeć, gdy czegoś szukasz. Żadne polecenie ich nie przywraca, zobacz [Odczytywanie kopii bez panelu](recovery.md#reading-a-backup-without-the-panel).

## Czego nie ma w kopii

- Katalog `.sp` witryny, który należy do panelu: są w nim sesje PHP, niedokończone przesyłanie plików i wyniki zadań crona. Tego, co wypisały [programy](programs.md), też nie ma w żadnej kopii. Po przywróceniu odwiedzający muszą zalogować się ponownie.
- Dane w [Redisie](redis.md#backups-and-restores) witryny: jej pamięć podręczna, a także kolejki zadań i sesje, jeśli je tam trzyma.
- Logi.
- Konta w panelu i reguły zapory nie są przywracane. Na nowym serwerze zakładasz konto i otwierasz swoje porty od nowa.
- Klucze SSH dopisane ręcznie do pliku witryny, których panel nie potrafi zapisać, na przykład z opcjami takimi jak `from=`. Pokazuje je zakładka SSH witryny.
- Pliki, których nikt nie mógł otworzyć, bo ich ścieżki mają ponad 4096 znaków. Panel podaje, ile ich było.
- Widoki, które korzystają z czegoś, czego już nie ma, oraz historia tabel wersjonowanych przez system (system-versioned).
- Atrybuty rozszerzone i listy kontroli dostępu (ACL). Po przywróceniu wszystko należy do użytkownika witryny. Plik, który miał dwie nazwy (twarde dowiązanie), staje się dwoma plikami, a plik z dziurami (sparse) zajmuje na dysku cały swój rozmiar.

To, co zmienia się w trakcie tworzenia kopii, trafia do niej w stanie z chwili, w której przyszła na to kolej. Pliki i baza danych witryny pochodzą więc z nieco różnych momentów.

## Gdzie są kopie i jak długo

| | Na serwerze | Zdalna |
|---|---|---|
| Miejsce | `/var/backups/simple-panel` | S3 lub SFTP, dodane przez Ciebie |
| Konfiguracja | robi ją instalator | `sudo simple-panel backup setup` |
| Jak często | codziennie około godziny 2; co 1, 6, 12 lub 24 godziny po wybraniu **Zmień** obok **Następna kopia** | razem z lokalną |
| Jak długo | 14 dni, dłużej na Twoje życzenie | tyle samo albo inaczej, według Twojego wyboru, chyba że używasz `--append-only` |

Jeśli jedno miejsce zawiedzie, drugie działa dalej. Strony **Pulpit** i **Kopie zapasowe** pokazują, które miejsce zawiodło, ostrzegają, gdy nie ma zdalnego miejsca, i informują o uszkodzeniach, które wykryło cotygodniowe sprawdzenie.

### Co mówi strona Kopie zapasowe

W części **Stan** przy każdym miejscu jest słowo, które mówi, jak się ono ma. Jeśli pasuje kilka, widać wszystkie, najgorsze na początku. **W porządku** oznacza, że ostatnia kopia całości się udała i jest aktualna, że każda witryna jest zapisana ze wszystkim, co do niej należy, że ostatnie sprawdzenie niczego nie wykryło i że stare kopie są usuwane. W innym razie zobaczysz coś z tej listy:

- **Nie udało się**: ostatnia kopia całości się nie udała albo nie objęła wszystkiego. Powód jest na górze strony.
- **Za stara** lub **Spóźniona**: ostatnia udana jest zbyt dawna albo żadna się jeszcze nie zakończyła, choć serwer używa tego miejsca już wystarczająco długo. Jeśli serwer był przez jakiś czas wyłączony, nowa kopia zaczyna się sama, a strona o tym informuje.
- **Przerwano**: kopia całości nie dobiegła końca, na przykład przez ponowne uruchomienie serwera. To, do czego nie doszła, ma tylko wcześniejsze kopie, a lista **Witryny z problemem** wymienia te witryny. Aby to nadrobić, wybierz **Zrób teraz kopię całości**.
- **Może uszkodzone**: cotygodniowe sprawdzenie wykryło problem. **Co zrobić** prowadzi do [odpowiednich kroków](#when-something-goes-wrong).
- **Niekompletna**: nie udało się zapisać jakiejś witryny, czegoś w jej kopii brakuje albo coś innego właśnie na niej pracowało, więc ostatnia kopia całości ją pominęła. Lista **Witryny z problemem** mówi, o którą chodzi i dlaczego. **Otwórz** prowadzi do jej zakładki **Kopie zapasowe**, gdzie możesz zrobić jej kopię albo przywrócić wcześniejszą.
- **Jeszcze nie wszystkie witryny**: od ostatniej kopii całości jakaś witryna została utworzona albo odzyskana.
- **Stare zostają**: żadna stara kopia nie jest usuwana, więc kopie zajmują coraz więcej miejsca. Powód jest nad nazwą miejsca.
- **Niesprawdzone**: ostatnie sprawdzenie było ponad trzy tygodnie temu albo jeszcze żadnego nie było.
- **Czas niepewny**: coś ma tam czas z przyszłości, więc zegar serwera chodzi źle teraz albo chodził źle wtedy. Dopóki się to nie wyjaśni, nie da się powiedzieć, z kiedy są kopie.
- **Adres nieznany**: nie da się odczytać ustawień zdalnego miejsca. `sudo simple-panel backup setup` tworzy nowe.
- **Jeszcze nieużywane** lub **Nowej jeszcze nie ma**: pierwsza kopia całości dopiero powstanie.
- **Nie wiadomo**: serwer nie podaje, czy ostatnia kopia całości została przerwana albo od kiedy działa, więc nie da się powiedzieć, czy któraś jest spóźniona.

Niżej, pod nazwą **Klucz odzyskiwania**, jest polecenie, które pokazuje ten klucz, dopóki serwer działa, na wypadek gdyby nikt go nie zapisał.

Zakładka **Kopie zapasowe** witryny mówi to samo o tej jednej witrynie: **Zapisana** oznacza, że jej ostatnia kopia w danym miejscu ma wszystko i jest aktualna oraz że ostatnia kopia całości jej nie pominęła.

### Gdy kopia się nie uda

**Pulpit** odróżnia awarię całego miejsca od kłopotów z pojedynczymi witrynami, tak samo jak [maile](notifications.md):

- **Miejsce:** nie da się z nim połączyć, nie udało się tam zapisać żadnej z kilku witryn, zabrakło miejsca, choćby tylko dla jednej witryny, albo nie zapisało się coś z samego panelu. To jest pilne.
- **Pojedyncze witryny:** jedno ostrzeżenie wymienia je wszystkie, z miejscem i powodem, na przykład tabelą, której nie da się odczytać. Ich wcześniejsze kopie zostają, a następna kopia całości próbuje ponownie. Aby spróbować od razu, wybierz **Zrób kopię teraz** na zakładce **Kopie zapasowe** witryny.
- **Witryny, które straciły bazę danych:** w MariaDB nie ma już bazy danych, którą panel ma na liście tej witryny. Nowe kopie zawierają wszystko inne, więc to nie jest pilne, ale kolejna próba tego nie naprawi. Przywróć bazy danych z wcześniejszej kopii albo usuń tę bazę w panelu, jeśli nie jest potrzebna.
- **Witryny, które nigdzie nie mają aktualnej kopii:** to też jest pilne. To, jaka kopia jest aktualna, zależy od tego, jak często powstają kopie, zobacz niżej. Jeśli serwer był przez jakiś czas wyłączony, sam robi potem kopię, a panel czeka na nią, zanim uzna to za pilne, chyba że witryna już wcześniej nie miała aktualnej kopii.

Nowa witryna, która nie ma jeszcze kopii, to nie problem: obejmie ją następna kopia całości. Ostrzeżenie znika, gdy w tym samym miejscu uda się następna kopia witryny, bez względu na to, kto ją zaczął.

Panel ostrzega też, gdy w jednym z miejsc brakuje dwóch kopii z rzędu: po 12, 24 lub 48 godzinach, jeśli kopie powstają co 6, 12 lub 24 godziny. Przy kopiach co godzinę ostrzega po 6 godzinach, bo tyle może trwać wysyłanie. Tę samą granicę **Pulpit** stosuje do czasu, przez jaki serwer działa bez pierwszej kopii w danym miejscu.

Miejsca są używane jedno po drugim: najpierw każda witryna jest zapisywana na serwerze, a potem każda w zdalnym miejscu. Dzięki temu żadna witryna nie czeka z zapisaniem na serwerze, aż inna zostanie wysłana. Nowa kopia całości zaczyna się jednak dopiero po zakończeniu poprzedniej: dopóki trwa zdalna, nie zaczyna się nowa lokalna. Wolne wysyłanie do zdalnego miejsca opóźnia więc następną kopię każdej witryny, także tę na serwerze: jeśli wysyłanie trwa u Ciebie godzinami, lokalnych kopii jest mniej, niż wynika z ustawień.

Dla każdej witryny z osobna zostają:

- wszystkie kopie z 14 dni przed jej najnowszą kopią oraz
- najnowsza kopia z każdego z ostatnich 14 dni, w których jakaś jest.

Jeśli więc kopie witryny przestaną powstawać albo stracisz cały serwer, stare kopie zostają bez względu na wiek. Gdy po długiej przerwie albo na nowym serwerze kopie znów zaczną powstawać, pierwsza nowa nie wypiera starych: każdy dzień z nową kopią zajmuje miejsce jednego starego dnia. Jeśli z nowymi kopiami jest coś nie tak, trzeba to zauważyć w ciągu około dwóch tygodni. Kopia poprzedniego stanu, która powstała przy przywracaniu, liczy się dla danego dnia tylko wtedy, gdy nie ma z niego innej.

### Dłuższe przechowywanie kopii

Aby przechowywać kopie przez inny czas, co najmniej 3 dni, wykonaj `sudo simple-panel backup retention --days 30`. To także usuwa kopie, które są wtedy za stare: z serwera od razu, a ze zdalnego miejsca przy następnej kopii całości. Najnowsza kopia każdej witryny zawsze zostaje.

Uszkodzenie może pozostać niezauważone dłużej niż kilka tygodni. Dlatego możesz dodatkowo zostawiać po jednej kopii z każdego tygodnia i miesiąca, co zajmuje znacznie mniej miejsca niż tyle samo dni. Najpierw sprawdź, ile by to było:

```sh
sudo simple-panel backup retention
```

Dla każdego miejsca to polecenie podaje, jak długo kopie są przechowywane, z kiedy jest najstarsza i ile miejsca zajmie najwyżej każdy kolejny tydzień, miesiąc i dzień, sądząc po ostatnich kopiach. Dla serwera podaje też, ile dysku kopie mogą jeszcze zająć. Niczego nie zmienia. Potem podaj, czego chcesz, na przykład:

```sh
sudo simple-panel backup retention --days 14 --weeks 8 --months 12
```

Oprócz dni zostaje wtedy dla każdej witryny najnowsza kopia z każdego z ostatnich 8 tygodni i z każdego z ostatnich 12 miesięcy, w których jakaś jest:

- Bieżący tydzień i miesiąc liczą się, gdy tylko mają kopię: jeśli kopia jest w każdym miesiącu, 12 miesięcy sięga w grudniu do ostatniej kopii ze stycznia. Tydzień zaczyna się w poniedziałek, a wszystkie czasy są w UTC.
- Tydzień lub miesiąc bez żadnej kopii się nie liczy. Te kopie zostają więc także wtedy, gdy serwer był długo wyłączony albo przepadł, a każdy nowy tydzień lub miesiąc zajmuje miejsce jednego starego.
- To, co już usunięto, nie wraca: tygodnie i miesiące zapełniają się od teraz.
- To, czego nie podasz, zostaje bez zmian, ale pierwsze polecenie dla danego miejsca musi zawierać `--days`. Samo `--days 30` nie zmienia niczego w tygodniach i miesiącach, a `--weeks 0 --months 0` je wyłącza.
- Polecenie podaje, ile kopii zniknie w każdym miejscu z powodu tej zmiany i z kiedy jest najstarsza. Jeśli zostawiasz mniej tygodni lub miesięcy niż dotąd, także pyta o zgodę, a skrypt musi podać `--yes`. Jeśli skracasz tylko liczbę dni, zaczyna od razu, żeby można było szybko zwolnić miejsce. Zawsze pyta jednak o miejsce, w którym w chwili podłączenia były już kopie, dopóki nie podasz, jak długo je przechowywać, a także wtedy, gdy dla jakiegoś miejsca nikt nigdy nie podał liczby i akurat nie da się z nim połączyć.

**W skrypcie zawsze podawaj `--yes`,** także z samym `--days`. Polecenie może zadać pytanie, a bez terminala i bez `--yes` zatrzymuje się wtedy i niczego nie zmienia.

W zdalnym miejscu często jest więcej przestrzeni niż na serwerze. `--only local` lub `--only remote` dotyczy tylko jednego z nich, na przykład `sudo simple-panel backup retention --days 14 --months 24 --only remote`.

### Kiedy znikają wszystkie kopie witryny

Tylko w przypadku witryny usuniętej w panelu albo poleceniem `simple-panel site delete` znikają z czasem wszystkie kopie, **także te z tygodni i miesięcy**: gdy ostatnia, zrobiona przy usuwaniu, jest starsza niż ustawiona liczba dni, czyli 14, jeśli nikt jej nie zmienił. Do tego czasu także tej witryny dotyczą zasady opisane wyżej. Jeśli ostatnia kopia nie dotarła do zdalnego miejsca, na przykład dlatego, że nie działało, starsze zostają tam, dopóki ich nie usuniesz, zobacz [niżej](#removing-backups-by-hand). Tak samo jest wszędzie, jeśli usuniesz witrynę z opcją `--without-backup`, a wtedy `backup restore --all` na nowym serwerze przywraca także tę witrynę.

Jeśli użyjesz nazwy usuniętej witryny ponownie, zanim to nastąpi, na przykład dla innego klienta, kopie poprzedniej witryny liczą się jako kopie nowej i zostają razem z nimi. Przy samych dniach znikają po mniej więcej tylu dniach z nową kopią. Przy tygodniach i miesiącach niektóre zostają dłużej: przy 12 miesiącach do chwili, gdy kopię ma 12 późniejszych miesięcy, czyli około roku. Jeśli nie mogą zostać, [usuń je ręcznie](#removing-backups-by-hand), zanim utworzysz nową witrynę.

Nic nie jest usuwane ze względu na wiek, dopóki zegar serwera nie jest zsynchronizowany albo są kopie z przyszłości: przy złym zegarze dobra kopia wygląda na starą. Strona **Kopie zapasowe** o tym informuje. Tylko Twoje własne polecenie `sudo simple-panel backup retention` mimo to usuwa kopie z serwera, bo może to być potrzebne przy pełnym dysku. Informuje wtedy o tym.

Kopie na serwerze zostawiają 5% jego dysku wolne (co najmniej 1 GB i najwyżej 10 GB). Gdy kopia potrzebowałaby więcej, zatrzymuje się z błędem, usuwa to, co zdążyła zapisać, i nie rusza wcześniejszych kopii. Zdalne kopie powstają dalej, dopóki nie zostanie jedna piąta tej rezerwy, bo miejsca na serwerze potrzebują tylko zrzuty baz danych, i to tylko na chwilę.

Panel może zaczynać kopie, zmieniać ich częstotliwość i przywracać witryny, także usunięte. Każde przywrócenie ktoś musi potwierdzić nowym kodem. Panel nie może usunąć kopii, skrócić czasu ich przechowywania ani ich wyłączyć. Może to zrobić tylko root na serwerze. Ktoś, kto włamie się do panelu, ale nie na serwer, nie może więc od razu zniszczyć Twoich kopii. Może jednak usunąć witrynę albo ją zepsuć, a wtedy jej kopie znikają z czasem w sposób opisany wyżej. Tyle masz czasu, żeby to zauważyć: 14 dni albo tyle, ile ustawiono przez `--days`, a nigdy mniej niż 3. Tygodnie i miesiące dają Ci więcej czasu przy witrynie, którą zepsuł, ale nie przy tej, którą usunął. Może też przywrócić usuniętą witrynę, która ma jeszcze kopię, a potem odczytać jej pliki i bazy danych. Jeśli ma to już nie być możliwe, [usuń jej kopie ręcznie](#removing-backups-by-hand), w każdym miejscu.

### Gdy nie chcesz kopii

Jeśli masz na nie miejsce, zostaw je, nawet gdy dostawca robi kopię całej maszyny: z niej trudno odzyskać jedną witrynę albo usuniętą bazę danych, a tutaj wystarczy kilka kliknięć. Jeśli mimo to nie chcesz żadnych kopii, wyłącz je na serwerze:

```sh
sudo systemctl disable --now simple-panel-backup.timer
```

Kolejne uruchomienia instalatora tego nie zmieniają, a `sudo systemctl enable --now simple-panel-backup.timer` włącza kopie z powrotem. Kopie, które już są, zostają, dopóki ich [nie usuniesz](#removing-backups-by-hand). Pulpit ostrzega wtedy, że żadna kopia nie jest zaplanowana, a po kilku dniach, że ostatnia jest stara. Wybierz **Ukryj** obok każdego z tych ostrzeżeń, a żaden mail nie będzie o nich przypominać. Tak samo możesz zrobić, jeśli wystarczą Ci kopie na tym serwerze, a pulpit upomina się o te w zdalnym miejscu. Sam panel celowo nie może wyłączyć kopii: ktoś, kto się do niego włamie, nie może mieć takiej możliwości.

## Zdalne miejsce na S3

Nadaje się każdy dostawca z interfejsem S3. Potrzebny jest bucket, który musi już istnieć, i klucz dostępu do S3, który pozwala w nim czytać, zapisywać i usuwać. Dla każdego serwera użyj osobnego bucketu albo przynajmniej osobnego katalogu (prefiksu): dwa serwery nigdy nie mogą korzystać z tego samego.

```sh
sudo simple-panel backup setup
```

Polecenie pyta o endpoint, bucket, katalog i klucze, sprawdza je i tworzy repozytorium. Ma ono ten sam klucz odzyskiwania co kopie na serwerze. Jeśli w tym miejscu nic jeszcze nie ma, przed utworzeniem repozytorium pojawia się pytanie. Potem zrób pierwszą kopię, która trwa najdłużej, i obejrzyj wynik:

```sh
sudo simple-panel backup run
sudo simple-panel backup list
```

Dopóki na serwerze nie ma żadnej witryny, lista podaje, kiedy sam panel został ostatnio zapisany w każdym miejscu.

Kopia jednej witryny może trwać w każdym miejscu 6 godzin albo dłużej, jeśli na to pozwolisz poleceniem `sudo simple-panel backup limit --hours 24`. Jeśli pierwsza kopia dużej witryny potrzebuje na Twoim łączu więcej czasu, zostaje przerwana, ale następna zaczyna tam, gdzie tamta skończyła.

Aby skonfigurować to ze skryptu, użyj opcji. Kluczy nigdy nie podaje się jako argumentów, bo widzi je każdy użytkownik serwera, lecz w pliku: w pierwszym wierszu klucz dostępu (access key), w drugim klucz tajny (secret key). Skrypt nie jest pytany, czy utworzyć repozytorium:

```sh
sudo simple-panel backup setup --non-interactive --s3-endpoint https://s3.eu-central-1.amazonaws.com --s3-bucket my-backups --s3-prefix server1 --s3-credentials-file /root/s3-keys
```

## Zdalne miejsce przez SFTP

Potrzebne jest konto na innym serwerze, z którym można się połączyć przez SSH. Panel tworzy do tego osobny klucz.

```sh
sudo simple-panel backup setup
```

Wybierz SFTP i podaj miejsce w postaci `USER@HOST:DIRECTORY`. Katalog bez `/` na początku leży w katalogu domowym użytkownika. Następnie polecenie:

1. pokazuje odcisk klucza drugiego serwera. Zanim odpowiesz `yes`, porównaj go z tym, który podaje Twój dostawca;
2. wypisuje klucz publiczny. Dodaj ten wiersz do `~/.ssh/authorized_keys` użytkownika na drugim serwerze i naciśnij Enter;
3. sprawdza logowanie i tworzy repozytorium.

W skrypcie użyj `--sftp backup@storage.example.com:panel/server1 --sftp-port 22 --sftp-fingerprint SHA256:...`. Pierwsze uruchomienie wypisuje klucz i kończy się błędem, bo nikt go jeszcze nie dodał. Dodaj go i wykonaj to samo polecenie ponownie.

## Zmiana zdalnego miejsca albo rezygnacja z niego

Strona **Kopie zapasowe** podaje, gdzie jest obecne. Aby używać innego miejsca, wykonaj ponownie `sudo simple-panel backup setup`: nowe zastąpi obecne. Aby nie mieć już żadnego zdalnego miejsca, wykonaj:

```sh
sudo simple-panel backup forget-remote
```

W obu przypadkach w poprzednim miejscu nic nie jest usuwane, a stare kopie nie znikają już stamtąd same. Zachowaj klucz odzyskiwania, dopóki te kopie mogą być potrzebne, a potem usuń je stamtąd samodzielnie. Polecenie mówi, który to klucz i co jeszcze zostało do zrobienia, na przykład usunięcie u dostawcy klucza do magazynu. Aby wrócić do tego miejsca, uruchom konfigurację ponownie. W skrypcie dodaj `--yes` do polecenia `backup forget-remote`.

## Jeśli ktoś przejmie serwer

Kto jest rootem na Twoim serwerze, ma też klucze do zdalnego miejsca. Kopie może wtedy ochronić tylko sam magazyn. Zrób jedną z tych rzeczy, a najlepiej obie:

**Wersjonowanie z blokadą obiektów (zalecane, tylko S3).** Włącz dla bucketu wersjonowanie i blokadę obiektów (object lock) z domyślnym czasem ochrony, na przykład 30 dni. Usunięty lub nadpisany obiekt zostaje wtedy jako starsza wersja, której nikt nie usunie przed czasem, nawet z Twoim kluczem do magazynu. Panel działa jak zwykle. Dodaj regułę cyklu życia (lifecycle), która po tym samym czasie usuwa nieaktualne wersje, bo inaczej bucket będzie rósł bez końca. Aby użyć kopii po ataku, skopiuj bucket w stanie sprzed ataku do nowego, na przykład poleceniem `rclone copy --s3-version-at "2026-12-20" ...`, i odzyskaj dane z niego.

**Klucz tylko do dopisywania (S3).** Daj serwerowi klucz, który nie może usuwać kopii, i uruchom konfigurację z `--append-only`. Serwer nigdy wtedy niczego tam nie usuwa i tak zostaje, dopóki nie uruchomisz konfiguracji z `--append-only=false` albo nie podłączysz tego miejsca do innego serwera, któremu trzeba to podać od nowa. Klucz potrzebuje `s3:ListBucket` i `s3:GetBucketLocation` dla bucketu, `s3:GetObject` i `s3:PutObject` dla wszystkiego w katalogu, a `s3:DeleteObject` tylko dla `locks/*` w tym katalogu. `s3:PutObject` nadal pozwala nadpisywać obiekty, więc wersjonowanie jest potrzebne także tutaj. Nic nie jest wtedy usuwane samo. Od czasu do czasu usuwaj stare kopie z własnego komputera, kluczem, który na to pozwala. Najpierw poszukaj kopii, w których brakuje plików:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots --host simple-panel-incomplete
```

Jeśli jakieś są, każdy wpis ma w swoim tagu, po `incomplete=`, ID takiej kopii. Najpierw usuń te kopie, a potem wpisy, które je wskazują. W przeciwnym razie jedna z nich może zostać uznana za najnowszą kopię witryny i znikną dobre, które są przed nią:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget ID ID ...
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --host simple-panel-incomplete --unsafe-allow-remove-all
```

Potem usuń stare:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --group-by host --keep-within 14d --keep-daily 14 --prune
```

Nie pomijaj żadnej z tych dwóch opcji: z samym `--keep-within` pierwsza nowa kopia po dwutygodniowej przerwie usunęłaby wszystkie wcześniejsze. Aby zostawić też po jednej z każdego z ostatnich tygodni i miesięcy, dodaj `--keep-weekly 8 --keep-monthly 12`. W czasie tych prac na serwerze nie może powstawać żadna kopia, bo jego restic i Twój mogłyby sobie przeszkadzać. Najpierw wykonaj tam `sudo systemctl stop simple-panel-backup.timer`, sprawdź, czy strona **Kopie zapasowe** nie pokazuje trwającej kopii, a na koniec wykonaj `sudo systemctl start simple-panel-backup.timer`.

**SFTP** nie ma takiej własnej ochrony: kto może zapisywać, może też usuwać. Użyj magazynu, który robi snapshoty niemożliwe do usunięcia z tego konta, albo innego serwera, który regularnie kopiuje ten katalog do siebie.

W każdym przypadku trzymaj klucz odzyskiwania i dane logowania do dostawcy magazynu poza serwerem.

## Kopia całego serwera

Jeśli z obrazu lub snapshotu u dostawcy tworzysz drugi serwer, na przykład żeby coś wypróbować, używa on tego samego zdalnego miejsca co oryginał: oba zapisują pod tymi samymi nazwami i każdy bierze blokady drugiego za własne. Taki serwer nadrabia też pominiętą kopię zapasową, w ciągu około pół godziny od pierwszego uruchomienia. Dlatego wykonaj na nim te polecenia **zaraz po pierwszym uruchomieniu**, albo gdy nie ma jeszcze dostępu do internetu:

```sh
sudo systemctl disable --now simple-panel-backup.timer
sudo systemctl stop simple-panel-backup.service
sudo simple-panel backup forget-remote --yes
```

Jeśli drugi serwer też ma mieć zdalne kopie, uruchom na nim `sudo simple-panel backup setup` i podaj osobny katalog. Pierwsze polecenie wyłącza też kopie na samym drugim serwerze; `sudo systemctl enable --now simple-panel-backup.timer` włącza je z powrotem.

## Przywracanie witryny

W panelu otwórz witrynę, a potem **Kopie zapasowe**. Wybierz kopię i to, czy chcesz przywrócić pliki, bazy danych, czy jedno i drugie, następnie wybierz **Dalej** i potwierdź kodem. Panel najpierw robi kopię obecnego stanu, więc możesz do niego wrócić. Witryna działa, gdy kopia jest pobierana, i jest wyłączona tylko przez chwilę na końcu. Jeśli coś się nie uda, witryna zostaje taka, jaka była.

**To, co zmieni się w witrynie po rozpoczęciu tej kopii, a przed zatrzymaniem witryny na końcu, przepada**, o ile należy do tego, co przywracasz: nowych zamówień, rejestracji i przesłanych plików nie będzie ani w kopii obecnego stanu, ani w przywróconej witrynie. Przy dużej witrynie lub wolnym łączu może to być godzina. Jeśli nie możesz sobie na to pozwolić, przed przywracaniem wyłącz witrynę na zakładce **Ustawienia**, a potem włącz ją z powrotem. Odwiedzający widzą wtedy błąd, a PHP, zadania crona i programy witryny się zatrzymują, więc nic się już nie zmienia. Zmienić coś może jeszcze tylko otwarta sesja SSH, klucz SSH albo program uruchomiony przez Ciebie poza panelem.

Gdy pliki są przywracane ze zdalnego miejsca, najpierw cała kopia witryny jest kopiowana na serwer, a zaraz po rozpakowaniu usuwana. Na ten czas potrzebuje tam drugi raz miejsca, najwyżej tyle, ile zajmują pliki i zrzuty. Jeśli miejsca jest za mało, przywracanie czyta wprost ze zdalnego miejsca i o tym informuje: to też działa, ale przy wielu małych plikach trwa znacznie dłużej.

Zakładka pokazuje też, jak zakończyło się ostatnie przywracanie witryny. Przydaje się to, gdy w międzyczasie panel lub jego agent uruchomi się ponownie: przywracanie, które się zaczęło, trwa dalej samo, choć jego operacja się zakończyła. To, które dopiero czekało na koniec tworzenia kopii witryny, już się nie zacznie, więc rozpocznij je ponownie.

Jeśli przywracasz bazy danych, wszystkie tabele w nich są takie jak w kopii. Baza usunięta od tamtej pory wraca, a baza, której nie ma w kopii, zostaje bez zmian. Jeśli witryna ma Redisa, jest on opróżniany, bo zadania i sesje, które w nim są, nie pasowałyby do pozostałych baz.

Jeśli witryna ma [programy](programs.md), przywracanie daje im 30 sekund na dokończenie tego, co robią, a potem to przerywa. Na końcu uruchamiają się ponownie, z plikami i bazami danych z kopii. Program, który witryna [wstrzymała](programs.md#pausing-a-program-from-the-site), pozostaje wstrzymany. Jeśli jakiegoś zadania nie wolno przerwać, wyłącz wcześniej ten program i zacznij dopiero wtedy, gdy ma stan „Wyłączony”.

Jeśli przywracasz tylko pliki, bazy danych zachowują zawartość, ale znów dostają hasła z tamtego czasu, bo takie są w konfiguracji w plikach. Tak samo jest, gdy przywracasz jedno i drugie. Jeśli więc od tamtej pory takie hasło zostało zmienione, bo znał je ktoś inny, po przywróceniu zmień je jeszcze raz przez **Nowe hasło** na zakładce **Bazy danych** i wpisz nowe do konfiguracji. Ustawienia, zadania crona, programy, klucze SSH i Redis z danymi zostają bez zmian. Podobnie [to, z czym witryna może łączyć się w sieci](sites.md#what-a-site-reaches). Jeśli przywracasz tylko pliki albo tylko bazy danych, zostają także ręczne zmiany w plikach, które panel tworzy dla witryny, takich jak jej virtual host. Usunięta tabela zadań crona też pozostaje usunięta, a inne brakujące pliki są zapisywane od nowa. Przywrócenie jednego i drugiego zapisuje wszystkie te pliki od nowa, tak jak ponowne zastosowanie ustawień witryny.

To samo na serwerze:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com                             # najnowsza, która nie powstała przy przywracaniu
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd --files # tylko pliki ze starszej
```

`--no-safety-backup` pomija kopię obecnego stanu, na przykład gdy dysk jest pełny.

Po przywróceniu „najnowsza” to nadal ostatnia zwykła kopia, a nie kopia stanu, który przywracanie zastąpiło. Polecenie o tym informuje. Aby wrócić do tamtego stanu, podaj ID jego kopii.

Po przywróceniu witryny w tle sama zaczyna się kopia jej nowego stanu. Kolejne przywracanie albo usunięcie witryny czeka na jej koniec. Jeśli przywrócona kopia nie jest tą, o którą chodziło, a nie chcesz czekać, operacja podaje, jak przerwać tworzenie nowej. Gdy ta kopia jest gotowa, „najnowsza” oznacza ten stan, także dla `backup restore --all` na nowym serwerze. Jeśli się nie uda, na przykład przez pełny dysk, samo przywracanie i tak się udało, a powód pokazuje strona **Kopie zapasowe**. `backup restore --all` zostawia to następnej kopii wszystkich witryn.

### Usunięta witryna

Przed usunięciem witryny panel robi jej ostatnią kopię, a jeśli ta się nie uda, nie usuwa witryny. Tego, co witryna zapisze po rozpoczęciu tej kopii, a przed swoim zatrzymaniem, może w niej nie być; przy dużej witrynie i wolnym łączu może to być godzina. Usuwanie, które się zaczęło, trwa dalej samo, także gdy panel uruchomi się w międzyczasie ponownie i operacja zostanie przerwana: strona witryny o tym informuje. Dopóki ta kopia istnieje, można z niej odzyskać witrynę.

W panelu otwórz **Kopie zapasowe**. Na liście **Nie ma na tym serwerze** są wszystkie takie witryny, także z wcześniejszego serwera. Wybierz **Przywróć** obok witryny, potem kopię, i potwierdź kodem. Jeśli panel ma jeszcze tę witrynę na liście, ten sam formularz jest na jej zakładce **Kopie zapasowe**. Jeśli witryna była w chwili usunięcia pusta albo zepsuta, wybierz wcześniejszą kopię.

Witryna wraca w całości, taka jak w tej kopii: pliki, bazy danych z hasłami, ustawienia, certyfikaty, zadania crona, programy i klucze SSH. Zanim potwierdzisz, sprawdź, co to oznacza:

- Jej Redis, jeśli go miała, wraca pusty.
- Jej programy i włączone zadania crona znów działają, na przykład wysyłają pocztę, także program, który był wstrzymany.
- Jeśli jej sieć była zamknięta, znów jest zamknięta, z ówczesnymi wyjątkami. Pytanie przed przywróceniem je wymienia i podaje, co jest dziś na tych portach. W przypadku [odwrotnego proxy](sites.md#a-reverse-proxy) podaje też ówczesną aplikację, do której znów trafiają żądania. Panel czyta w tym celu kopię, co może potrwać półtorej minuty, jeśli jest ona w zdalnym miejscu. Jeśli nie da się jej odczytać, pytanie o tym mówi, a witrynę i tak możesz odzyskać. Jeśli to inny serwer niż wtedy, sprawdź potem zakładkę **Sieć**: port 3000 albo `10.0.0.5` może tu być czymś innym. Jeśli sieć była wtedy otwarta, znów jest otwarta. Serwer, który [nie może załadować reguł](server.md#the-rules-for-the-network) potrzebnych do zamknięcia sieci, nie odzyska witryny, której sieć była zamknięta.
- Ówczesne klucze SSH znów pozwalają się zalogować, także klucz, który od tamtej pory został usunięty. Sprawdź potem zakładkę **SSH**.
- Bazy danych mają ówczesne hasła, także jeśli od tamtej pory zostały zmienione, bo znał je ktoś inny. W takim razie wybierz potem **Nowe hasło** na zakładce **Bazy danych** i wpisz nowe do konfiguracji aplikacji.
- Jeśli ktoś włamał się do witryny, wybierz kopię sprzed włamania.

Jeśli panel miał jeszcze tę witrynę na liście z innymi ustawieniami, zadaniami crona, programami, kluczami SSH lub Redisem, zastępują je te z kopii. Witryna, która jest na serwerze, nigdy nie jest w ten sposób zastępowana: jeśli w międzyczasie wróciła albo jeśli inna witryna ma już jej nazwę lub jedną z jej innych nazw, panel o tym informuje i niczego nie zmienia. Dopóki przywracanie czeka lub trwa, żadna inna witryna nie może dostać tej nazwy. Jeśli przywracanie się nie uda albo zostanie przerwane, na serwerze nie zostaje nic z tej witryny i możesz zacząć je jeszcze raz. Jeśli tylko panel lub jego agent uruchomi się ponownie, przywracanie, które się zaczęło, trwa dalej samo, a witryna pojawia się, gdy jest kompletna.

To samo na serwerze:

```sh
sudo simple-panel backup restore --site shop.example.com
```

Jeśli są starsze kopie, polecenie podaje ostatnią sprzed usunięcia. `sudo simple-panel backup list --site shop.example.com` pokazuje wszystkie, a `--snapshot` z ID przywraca inną. Witryna pojawia się w panelu sama, gdy otworzysz **Pulpit** albo **Witryny**. Jeśli panel ma ją jeszcze na liście z innymi ustawieniami, strona witryny o tym informuje i proponuje ich zastosowanie.

Aby usunąć witrynę bez ostatniej kopii, wykonaj `sudo simple-panel site delete shop.example.com --without-backup`. Polecenie pyta o nazwę witryny; skrypt musi podać `--yes`. Witryna usunięta tym poleceniem zostaje w panelu na liście ze stanem „Nie ma na serwerze”. Jej strona prowadzi do przywracania, jeśli jest jakaś kopia, pozwala usunąć ją także z panelu albo tworzy ją od nowa, pustą, gdy potwierdzisz to kodem.

## Ręczne usuwanie kopii

Panel nie ma do tego polecenia. Aby usunąć wszystkie kopie witryny, której nie ma już na serwerze, na przykład z magazynu na serwerze:

```sh
sudo flock /run/simple-panel-backup-local.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune
```

`flock` nie dopuszcza w tym czasie kopii robionych przez panel. Używaj go zawsze, gdy zmieniasz coś w tym katalogu.

W przypadku zdalnego miejsca otwórz powłokę roota przez `sudo -i` i użyj adresu, który pokazuje strona **Kopie zapasowe**. Na S3 najpierw ustaw klucze, a także `AWS_DEFAULT_REGION`, jeśli przy konfiguracji podano region:

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --host old.example.com --unsafe-allow-remove-all --prune
```

Przez SFTP restic musi logować się tak jak panel, jego kluczem i z jego listą znanych serwerów:

```sh
flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r sftp://USER@HOST:22/DIRECTORY -o sftp.args="-F none -i /etc/simple-panel/backup/sftp_key -o IdentitiesOnly=yes -o UserKnownHostsFile=/etc/simple-panel/backup/sftp_known_hosts" forget --host old.example.com --unsafe-allow-remove-all --prune
```

Potrzebne są do tego dane logowania, które pozwalają tam usuwać. Jeśli Twój magazyn zachowuje usunięte obiekty, na przykład przez blokadę obiektów, znikną one dopiero po upływie swojego czasu. Panel pokazuje te kopie na liście aż do następnej kopii wszystkich witryn.

## Gdy coś pójdzie nie tak

Komunikaty serwera są po angielsku, więc podajemy je tu tak, jak je zobaczysz.

- **„The disk with ... has only ... free”**: na dysku zostało mało miejsca. Żadna wcześniejsza kopia nie została usunięta, a zdalne kopie przez jakiś czas powstają dalej. Zobacz [Pełny dysk](#the-disk-is-full).
- **„No answer within 1m”**: ze zdalnym miejscem nie da się połączyć albo odrzuca ono klucze. Reszta komunikatu mówi, co jest przyczyną. Aby zmienić klucze, uruchom ponownie `sudo simple-panel backup setup`.
- **„... is locked by others”**: program, który używa tego miejsca, zostawił tam blokadę, najpewniej dlatego, że został nagle przerwany. Panel sam usuwa własne blokady, ale nie cudze, bo ich właściciele mogą jeszcze pracować. Komunikat podaje nazwę drugiego serwera i to, kiedy ostatnio tam był. Jeśli tego serwera już nie ma, wykonaj `sudo simple-panel backup unlock`. To samo polecenie usuwa uszkodzoną blokadę. Jeśli tamten serwer nadal działa, nie może używać tego miejsca: najpierw wyłącz na nim kopie. Przy ręcznym użyciu restica to samo robi `restic unlock`.
- **„The backup got no further for 30 minutes” lub „was not done after 6 hours”**: tworzenie kopii tej witryny zostało przerwane, żeby przyszła kolej na inne, a następnym razem będzie ona ostatnia. Być może coś w plikach witryny każe resticowi czekać, na przykład potok nazwany podstawiony w miejsce pliku, albo są tam pliki z dziurami, mające wiele terabajtów; znajdują je `sudo find /var/www/DOMAIN -type p` i `sudo find /var/www/DOMAIN -size +100G`. Usuń je przez SFTP lub SSH jako użytkownik witryny i nie wklejaj ich nazw do powłoki roota: wybrała je witryna. Jeśli witryna jest naprawdę tak duża albo Twoje łącze tak wolne, daj więcej czasu poleceniem `sudo simple-panel backup limit --hours 24`. Ceną jest to, że dopóki trwa ta kopia, nie zaczyna się żadna inna, także na serwerze. Po dużym pierwszym wysyłaniu przywróć więc limit: `sudo simple-panel backup limit --hours 6`.
- **„The clock of this server is not synchronized”** lub **„have a time in the future”**: zegar serwera nie jest synchronizowany (w panelu: „Zegar tego serwera nie jest synchronizowany”) albo jakieś kopie mają czas z przyszłości. Nowe kopie powstają, ale żadna nie jest usuwana ze względu na wiek, więc dysk powoli się zapełnia. `sudo simple-panel setup` włącza program, który ustawia zegar. Jeśli zegar chodzi dobrze i tylko niektóre kopie mają zły czas, komunikat zawiera polecenie, które mówi o tym panelowi.
- **„A backup, a restore or another setup is running on this server”**: `sudo simple-panel backup setup` zmienia zdalne miejsce tylko wtedy, gdy nic go nie używa, a teraz trwa tworzenie kopii, przywracanie albo inna konfiguracja. Uruchom to polecenie ponownie, gdy się zakończy; pokazuje to strona **Kopie zapasowe**.
- **„There is another one now than the one that was set up”**: ktoś podstawił inne kopie w miejsce tych, które zna panel, na przykład ze starego dysku. Komunikat zawiera polecenie, po którym panel będzie ich używać.
- **„A restore of ... needs the database ...”**: przywracanie rezerwuje nazwy swoich baz danych i ich użytkowników, dopóki się nie zakończy. Poczekaj na to albo wybierz inną nazwę.
- **Kopia jednej witryny się nie udaje, a pozostałych tak**: **Pulpit** i strona **Kopie zapasowe** podają, której to dotyczy i dlaczego. Jej wcześniejsze kopie zostają, zobacz [Gdy kopia się nie uda](#when-a-backup-fails).
- **„MariaDB does not have the database ... any more”**: tej bazy danych już nie ma, bo usunęła ją sama witryna. Jej użytkownik bazy danych może to zrobić. Nowe kopie zawierają wszystko inne. Ostatnia, w której ta baza jest, zostaje, dopóki nie zdecydujesz: przywróć z niej bazy danych witryny albo usuń tę bazę w panelu, jeśli nie jest potrzebna.
- **Wyłączony harmonogram albo brak repozytorium**: `sudo simple-panel setup` możesz uruchomić w każdej chwili. Włącza kopie z powrotem, chyba że ktoś je wyłączył, tworzy nowe repozytorium, jeśli go nie ma, i o tym informuje.
- **Sprawdzenie wykryło błąd**: coś w repozytorium jest uszkodzone. Przenieś katalog `/var/backups/simple-panel` w inne miejsce i uruchom `sudo simple-panel setup`, a w przypadku zdalnego miejsca użyj innego katalogu, żeby nowe kopie były dobre. Zachowaj stare repozytorium: większość nadal da się odczytać.
- **Przywracanie zostało przerwane**, na przykład przez ponowne uruchomienie serwera: w ciągu minuty od startu panel przywraca witrynę do poprzedniego stanu.
- **„... could not all be created again”** po nieudanym przywracaniu: tabele i pliki są takie jak przedtem, ale MariaDB odrzuciła któryś z widoków, wyzwalaczy, procedur lub funkcji, zwykle dlatego, że utworzył go root, a użytkownikowi witryny tego nie wolno. Komunikat podaje nazwę pliku, w którym są wszystkie, i polecenie, które wczytuje go jako użytkownik bazy danych, na przykład `sudo cat /var/lib/simple-panel/backup/kept/shop-20261223-100000.sql | mariadb --sandbox --binary-mode --skip-local-infile --force --user=shop --password shop`. Pyta ono o hasło tego użytkownika, które jest w konfiguracji witryny, i tworzy wszystko, co wolno mu utworzyć. **Nigdy nie wczytuj tego pliku jako root MariaDB**, także przez `sudo mariadb`: jego zawartość napisała witryna, a ktoś, kto się do niej włamał, może ukryć tam instrukcje, które wykonałyby się wtedy z pełnymi uprawnieniami. Przeczytaj plik i utwórz ręcznie to, co utworzył root. Potem zastosuj ponownie ustawienia witryny w panelu.
- **„Something still holds a lock on the database ...”**: transakcja, która została przygotowana (`XA PREPARE`) i porzucona, trzyma swoje blokady bez żadnego połączenia, a przywracanie lub usuwanie czeka na nią na próżno. Zwykłe aplikacje takich nie używają, więc może to być dzieło kogoś, kto włamał się do witryny. Komunikat podaje, ile ich jest, i zawiera gotowe polecenie, które je kończy; MariaDB nie mówi, do której witryny należą. Użyj tylko tego polecenia. **Nie wklejaj do powłoki ID, które wypisuje `XA RECOVER`**: wybrała je witryna i może ono zawierać polecenie.
- **Witryna pozostaje wyłączona po przerwanym przywracaniu**: jej tabele jeszcze nie wróciły, najpewniej dlatego, że MariaDB nie działa. Dopóki nie wrócą, nie działają jej PHP, zadania crona ani programy, bo jej pliki pracowałyby na tabelach z innego czasu. nginx nadal podaje jej pliki statyczne, strony PHP pokazują błąd, a panel mówi dlaczego. Uruchom MariaDB poleceniem `sudo systemctl start mariadb`; reszta dzieje się sama w ciągu minuty. Jeśli wolisz taką witrynę usunąć, `sudo simple-panel site delete DOMAIN --without-backup` najpierw mówi, w której bazie danych są jej tabele i jak je skopiować.
- **„A place did not answer, so a newer backup may be there”**: jedno z miejsc nie odpowiedziało i może w nim być nowsza kopia, a przywracanie trwa dalej z tą, którą znalazło. Jeśli chcesz nowszej, przerwij, rozwiąż problem i wykonaj polecenie ponownie.
- **„This backup has settings that this version of the panel does not have”**: tę kopię zrobiła nowsza wersja panelu. Najpierw zaktualizuj panel. Inaczej witryna mogłaby wrócić bez czegoś, co ogranicza, kto może ją odwiedzać.
- Szczegóły są w dzienniku systemowym: `sudo journalctl -u 'simple-panel-backup*' -u 'simple-panel-restore*'`.

### Pełny dysk

Panel też potrzebuje trochę miejsca, żeby ktoś mógł się zalogować i zacząć operację. Trzyma na to 8 MB, które zwalnia, gdy nic już nie da się zapisać: spróbuj wtedy jeszcze raz i wyłącz albo usuń witrynę, która zapełnia dysk. Gdy i to miejsce się skończy, zalogowana osoba może czytać strony jeszcze przez najwyżej godzinę, ale nikt nie może się zalogować, a po ponownym uruchomieniu panel pokazuje tylko stronę, która o tym mówi. Wszystko, co jest tu opisane, działa przez SSH, także wtedy. Gdy miejsce się znajdzie, panel uruchamia się sam.

1. Skróć czas przechowywania kopii. To działa także na pełnym dysku, od razu usuwa starsze kopie i podaje, ile miejsca to zwolniło. Najnowsza kopia każdej witryny zostaje, a dzięki `--only local` zdalne miejsce zachowuje to, co ma. Jeśli na dysku są też kopie utraconego serwera, które ten serwer przejął, liczba dotyczy także ich, więc podaj taką, która dla nich wystarczy:

   ```sh
   sudo simple-panel backup retention --days 7 --only local
   ```

   Jeśli przechowujesz kopie tygodniowe lub miesięczne, zostają. `sudo simple-panel backup retention --weeks 0 --months 0 --only local` usuwa z serwera także je, na zawsze, i wcześniej o to pyta.

2. Jeśli to nie wystarczy, sprawdź, co zajmuje miejsce. Usuń duże pliki, których nikt nie potrzebuje, albo całe witryny:

   ```sh
   sudo du -xh --max-depth=1 /var/www /var/backups /var/log /var/lib/mysql /var/lib | sort -h | tail -n 20
   sudo simple-panel site delete old.example.com --without-backup
   ```

   Drugie polecenie pyta o nazwę witryny i nie robi ostatniej kopii, która znów potrzebowałaby miejsca. Wcześniejsze kopie witryny zostają. Aby usunąć pojedyncze pliki witryny, zaloguj się jako jej użytkownik przez SFTP lub SSH. Witryna może nadać plikom dowolne nazwy, także takie, w których jest polecenie, więc nie wklejaj ich do powłoki roota.

3. Gdy miejsce już jest, przywróć liczbę dni i zrób nową kopię. Pierwsze polecenie podało, jaka była wcześniej; jeśli nikt jej nie zmieniał, to 14.

   ```sh
   sudo simple-panel backup retention --days 14 --only local
   sudo simple-panel backup run
   ```

Jeśli dysk nadal jest tak pełny, serwer potrzebuje większego.
