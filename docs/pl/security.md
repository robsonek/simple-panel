# Bezpieczeństwo

Panel jest zrobiony tak, aby można było łączyć się z nim z internetu, bez VPN. Ta strona mówi, co chroni serwer, co go nie chroni i co należy do Ciebie.

## Co należy do Ciebie

1. Wykonaj [`sudo simple-panel ssh confirm`](installation.md#two-steps-that-make-the-server-safe), aby SSH przyjmowało tylko klucze.
2. Miej [kopie zapasowe poza serwerem](backups.md#a-remote-place-on-s3), najlepiej w miejscu, [w którym niczego nie można usunąć](backups.md#if-somebody-takes-the-server-over).
3. Trzymaj klucz odzyskiwania gdzie indziej niż na serwerze.
4. Aktualizuj to, co jest w witrynach: WordPressa, jego wtyczki i pakiety swoich projektów. Panel tego nie robi.
5. Od czasu do czasu zaglądaj na **Pulpit**.
6. Jeśli zawsze łączysz się z tych samych adresów, [wpuszczaj tylko je](access.md#letting-only-some-addresses-in).

## Co chroni serwer

- **Dwa zabezpieczenia, a jeśli chcesz, trzecie:** Twoje hasło, a potem kod z aplikacji uwierzytelniającej. nginx może przed nimi pytać o [jeszcze jedno hasło](access.md#a-password-in-front-of-the-panel). Wszystko, co daje trwały dostęp albo coś niszczy, za każdym razem wymaga nowego kodu.
- **Klucze dostępu:** [klucz dostępu](access.md#passkeys) może zastąpić Twoje hasło i kod, ale nie hasło, o które może pytać nginx. Potwierdza dokładnie to, co pokazuje strona, i tylko raz: jego podpis nie nadaje się do innej witryny, innego formularza ani innej sesji. Powstaje dla domeny panelu i za każdym razem musi sprawdzić, kim jesteś. Panel nie przechowuje przy tym niczego, czym ktoś mógłby się zalogować.
- **Dwa procesy:** ten, który odpowiada przeglądarce, nie ma na serwerze żadnych uprawnień. Może tylko poprosić drugi, który działa jako root, o operację ze stałej listy. Nie ma na niej operacji takiej jak „wykonaj to polecenie” albo „zapisz ten plik”.
- **Maile bez uprawnień:** jeśli masz [powiadomienia](notifications.md), wysyła je program, który ma własnego użytkownika. Ma hasło do serwera poczty, a nie widzi ani witryn, ani kopii zapasowych, ani bazy danych panelu. Panel z kolei nie ma tego hasła.
- **Panel, do którego nie sięga żadna witryna:** ma port witryn, ale odrzuca wszystko, co przychodzi z samego serwera, zanim zbuduje stronę, także przez [odwrotne proxy](sites.md#a-reverse-proxy). Żadna witryna nie może dostać jego nazwy. Jeśli [publiczny adres serwera jest u dostawcy](#what-remains), witryna trafia tam na logowanie jak wszyscy inni.
- **Odizolowane witryny:** każda witryna ma własnego użytkownika, własny proces PHP i własny sandbox dla PHP, zadań crona, programów i SSH. Jedyne, co witryna może zlecić rootowi, to przeładowanie własnego PHP i ponowne uruchomienie własnych programów, a na to, jak to się odbywa, nie ma żadnego wpływu. Może też zapytać o własny stan, co niczego nie zmienia i nic nie mówi o serwerze ani o innych witrynach.
- **Ostrożne zmiany:** konfiguracja jest testowana, zanim zacznie działać, a jeśli coś się nie uda, wraca poprzednia.
- **Aktualizacje:** są instalowane codziennie i nie czekają na nową wersję panelu.
- **Pakiety, które możesz sprawdzić:** pakiety panelu są podpisane kluczem, którego nie ma na GitHubie, a [każdy może sprawdzić](installation.md#where-a-package-comes-from), że zbudowano je z publicznego kodu.
- **Żadnych zgłoszeń bez Twojej zgody:** PHP przy każdym uruchomieniu zgłaszałoby swoją wersję autorowi swoich pakietów, a panel zatrzymuje to na serwerze, dopóki na to nie zezwolisz, zobacz [Co zgłasza PHP](access.md#what-php-reports).
- **Zablokowane adresy:** kto w ciągu dziesięciu minut poda pięć błędnych haseł do SSH, przez godzinę się z nim nie połączy. W panelu czeka 15 minut, a wszyscy inni spod jego adresu zachowują witryny.
- **Logowanie, które może widzieć każdy:** bez konta można otworzyć tylko logowanie, link do nowego konta, którego nikt nie zgadnie, i pliki tych stron. Wszystko to ma ograniczenia dla każdego adresu, a to, co ktoś tam wysyła, jest małe i kończy się po dziesięciu sekundach. Kto jest zalogowany, pracuje dalej, gdy inni zgadują. Jeśli atakuje naraz bardzo wiele sieci, panel zajmuje najwyżej 512 MB pamięci, a gdy to nie wystarczy, sam uruchamia się ponownie. Jeśli na serwerze nie ma wyraźnie więcej wolnej pamięci, system może mimo to zakończyć także programy witryn.
- **Zgadywanie przez innych nie liczy się dla przeglądarki, której używasz:** ta, z której udało się zalogować, jest znana przez 90 dni, do następnej zmiany hasła, i ma własne pięć prób co 15 minut. Dowodzi tego plikiem cookie, który niczego nie otwiera: kto go ukradnie, może sprawdzić tyle samo haseł i dalej potrzebuje Twojego hasła i kodu. Klucz dostępu nie ma takiego ograniczenia, bo nikt go nie zgadnie. Obcy, którzy zgadują, mogą kazać czekać nowemu urządzeniu, i [na to jest sposób](access.md#lost-access).

## Czego witryna nie może

Program, który buduje własny sandbox, nie działa w witrynie, na przykład Chrome bez `--no-sandbox` albo kontenery bez roota. Nie działają też programy 32-bitowe. Witryna nie może wybrać portu, na którym chce nasłuchiwać.

W sieci witryna może używać TCP, UDP i pinga, a niczego więcej strony internetowe i ich narzędzia nie potrzebują. Inne protokoły, takie jak SCTP, są odrzucane, bo prawie nikt ich nie używa i błędy w nich mogłyby latami pozostać niezauważone. Program, który woli MPTCP, gdy może go użyć, jak wiele programów w Go, sam przechodzi na TCP. Dotyczy to użytkowników witryn, którzy mają numery od 20000 do 29999, a nie innych programów na serwerze.

Programy witryny mogą rozmawiać ze sobą przez gniazdo, które jest plikiem w jej katalogu. Witryna nie może połączyć się z gniazdem o nazwie abstrakcyjnej, którą zapisuje się jako `@name` i która nie jest plikiem, nawet z własnym. Nadal może na takim gnieździe nasłuchiwać, a inni użytkownicy serwera mogą się z nim tam połączyć, więc niech program nasłuchuje na pliku.

Ta blokada działa, zanim uruchomi się pierwszy program witryny.

### Jej programy

[Program, który działa cały czas](programs.md), może tyle co zadanie crona tej witryny i nic więcej: działa jako ten sam użytkownik w tym samym sandboxie. Kto przejął witrynę, nie może dodać programu, bo do tego potrzebny jest panel i kod. Może jednak zmienić pliki, które program uruchamia, a wtedy jego kod działa cały czas. Może też wstrzymać programy tej witryny poleceniem `simple-panel program`, co panel pokazuje, ale nie programy innej witryny. Wyłączenie witryny zatrzymuje program w ciągu 30 sekund.

### Jej Redis

Do [Redisa](redis.md) witryny ma dostęp tylko ona sama i każdy, kto uruchamia w niej programy: Redis nie ma hasła i nie nasłuchuje na żadnym porcie, a żadna inna witryna nie może otworzyć jego gniazda ani plików. Ktoś, kto przejął witrynę, może wszystko w nim czytać, zmieniać i usuwać, także sesje odwiedzających. Może go też stale obciążać i znieść limit jego pamięci: wtedy obowiązuje już tylko limit całej witryny, czyli 75% pamięci serwera łącznie dla jej PHP, zadań crona, programów, Redisa i PostgreSQL. Redis działa jako użytkownik witryny, w sandboxie ostrzejszym niż ten dla PHP i bez sieci, więc nikt nie dostanie się przez niego dalej niż przez samą witrynę.

### Jej bazy danych

W **PostgreSQL** każda witryna, która ma w nim bazę, ma własny serwer. Działa on jako użytkownik witryny, w sandboxie ostrzejszym niż ten dla PHP: nie widzi żadnych plików poza własnymi danymi i nie uruchamia innych programów. Żadna inna witryna nie ma do niego dostępu. Ktoś, kto przejął witrynę, może w nim wszystko, także jako jego administrator `postgres`, i może go zatrzymać. Nie dostanie się jednak przez niego dalej niż przez samą witrynę, a jeśli zużyje jego połączenia, blokady albo pamięć, czeka tylko ta witryna.

**MariaDB** jest jedna dla wszystkich witryn. Użytkownik bazy danych ma dostęp tylko do niej, a nigdy do baz innych witryn. Przejęta witryna może jednak stale obciążać MariaDB, a wtedy na swoje bazy czekają też inne.

## Co pozostaje

Witryna łączy się z usługami na serwerze i w jego sieciach prywatnych tylko wtedy, gdy [na to zezwolisz](sites.md#what-a-site-reaches). Aplikacji za odwrotnym proxy to nie ogranicza. Wymagaj uwierzytelniania także wtedy, gdy usługa nasłuchuje tylko na localhost. Daj każdej witrynie osobne dane logowania, z dostępem tylko do danych tej witryny.

Nawet bez żadnego wyjątku witryna ma dostęp do tego:

- **Serwery nazw:** port 53 tego serwera i adresów w sieciach prywatnych, przez UDP i TCP. Jeśli masz tam serwer nazw, który bez klucza przyjmuje zmiany albo wydaje całe strefy, ustaw w nim klucz.
- **Cały internet.** Jeśli publiczny adres tego serwera nie jest na samym serwerze, tylko u Twojego dostawcy, jak w AWS, Google Cloud i Oracle Cloud, należy on do internetu: witryna ma tam wtedy dostęp do tego, do czego mają wszyscy, na przykład do SSH i panelu, o ile pozwalają na to zapory.
- **Serwer nazw Azure pod adresem 168.63.129.16.** Na każdym innym porcie tego adresu, gdzie Azure mówi swoim serwerom, co mają robić, połączenia witryny są odrzucane. Adresy, pod którymi chmury wydają tajne dane serwera, są zamknięte na wszystkich portach, także wtedy, gdy zezwolisz na sieć, w której leżą.
- **Sieć prywatna za prefiksem NAT64 Twojego dostawcy.** Panel zna tylko zwykłe prefiksy, `64:ff9b::/96` i `64:ff9b:1::/48`.
- **To, z czym łączy się MariaDB,** jeśli włączony jest w niej silnik taki jak FEDERATED, zobacz [Inne bazy danych](databases.md#other-databases).

Bazę danych z [bezpośrednim dostępem](databases.md#direct-access) chronią tylko zapora i hasło. Wszystkie takie bazy w MariaDB mają wspólne adresy: kto jest wpuszczany do jednej z nich, może próbować zalogować się też do każdej innej. W PostgreSQL każda ma własne, ale kto włamie się do witryny, może wpuścić z tych adresów innych bez hasła. Wyłącz ten dostęp, gdy nikt go już nie potrzebuje.

Jądro systemu ma jedną listę połączeń wszystkich programów razem. Witryna może ją zapełnić, a wtedy nowe połączenia nie udają się nikomu, dopóki znów nie będzie na niej miejsca. `sudo journalctl -k` pokazuje wtedy „nf_conntrack: table full, dropping packet”.

Witryna może się dowiedzieć, jakie inne witryny są na serwerze, a często też, co w nich działa: lista użytkowników i lista wszystkich otwartych gniazd są dostępne dla każdego programu na serwerze, a nazwy witryn są na obu. To, w jaki sposób nie udaje się połączenie, mówi jej to samo o porcie: czy ktoś na nim nasłuchuje. Nie może czytać plików, baz danych ani żądań innych witryn.

Nie dawaj witrynie nazwy, która jest subdomeną domeny panelu, takiej jak `shop.panel.example.com`. Przeglądarki pozwalają takiej witrynie prosić o klucze dostępu do panelu. Tym, co dostanie, nie zaloguje się do panelu, bo przeglądarka podpisuje także adres strony. Jeśli jednak zgodzisz się na jej prośbę, może zastąpić Twój klucz dostępu takim, którego panel nie zna. Zaloguj się wtedy hasłem i kodem i dodaj nowy.

Witryny korzystają ze wspólnego miejsca na dysku. Panel nie ogranicza ani miejsca, ani liczby plików, które może zająć witryna. Ostrzega, gdy dysk jest [prawie pełny](server.md#a-disk-that-is-almost-full), także gdy chodzi o liczbę plików, i pokazuje, ile zajmuje każda witryna. Przejęta witryna może jednak zapełnić dysk w ciągu kilku minut.

Ktoś, kto przejmie proces panelu odpowiadający przeglądarce, nie może stać się rootem, ale może zmieniać i usuwać witryny. Może też odzyskać usuniętą witrynę, dopóki jest jej kopia zapasowa, a potem czytać jej pliki i bazy danych. Jeśli nikt nie ma już mieć do nich dostępu, [usuń jej kopie zapasowe](backups.md#removing-backups-by-hand) na serwerze i w zdalnym miejscu. Kopii zapasowej usunąć nie może, ale kopie usuniętej witryny znikają po dwóch tygodniach, chyba że ustawiono inny czas. Przed kimś, kto jest rootem, chroni tylko zdalne miejsce, które odmawia usuwania, zobacz [Jeśli ktoś przejmie serwer](backups.md#if-somebody-takes-the-server-over).

Projekt jest młody. Wiele razy był przeglądany i testowany na prawdziwych maszynach z Debianem, ale nie było jeszcze niezależnego audytu bezpieczeństwa.

## Jeśli ktoś włamał się do witryny

1. [Wyłącz witrynę](sites.md#turning-a-site-off) i usuń jej klucze SSH. To zatrzymuje jej PHP, zadania crona i programy oraz kończy jej sesje SSH. Jeśli któraś z jej baz danych ma [bezpośredni dostęp](databases.md#direct-access), też go wyłącz.
2. Przejrzyj zakładki **Cron** i **Programy** i usuń to, czego nie znasz.
3. Przywróć pliki i bazy danych z kopii zapasowej sprzed włamania, zobacz [Jedna witryna jest zepsuta](recovery.md#one-site-is-broken).
4. Ustaw każdej bazie danych [nowe hasło](databases.md#a-lost-password) i zmień wszystkie inne hasła, które były w plikach witryny.
5. Zaktualizuj aplikację i jej wtyczki, zanim znów włączysz witrynę. Inaczej włamanie się powtórzy.

Jeśli witryna ma Redisa albo bazę danych w PostgreSQL, przywróć nie tylko pliki, ale też bazy danych. Tylko to opróżnia Redisa, więc kończą się sesje sprzed włamania, i tylko to daje witrynie nowy PostgreSQL, w którym nie ma już nic z tego, co ktoś dodał, na przykład własnego użytkownika.

Z tej witryny nie można czytać innych. Jeśli jednak któraś z nich ma tę samą lukę albo te same hasła, sprawdź ją także.

## Zgłaszanie problemu z bezpieczeństwem

Użyj [prywatnego zgłoszenia](https://github.com/robsonek/simple-panel/security/advisories/new), a nie publicznego. We wszystkich innych sprawach [otwórz zgłoszenie](https://github.com/robsonek/simple-panel/issues).
