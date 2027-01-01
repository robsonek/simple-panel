# Logowanie i dostęp

Panel ma dwa zabezpieczenia: Twoje własne hasło i kod z Twojej aplikacji uwierzytelniającej. Oba może zastąpić [klucz dostępu](#passkeys). Możesz postawić przed nimi trzecie, zobacz [Hasło przed panelem](#a-password-in-front-of-the-panel).

## Logowanie

1. Otwórz adres panelu, na przykład `https://panel.example.com/`.
2. Wpisz swój login, swoje hasło i kod, który aplikacja teraz pokazuje, i wybierz **Zaloguj się**.

Sesja kończy się po godzinie, w której nic nie robisz, a najpóźniej po 12 godzinach. Aby zakończyć ją samodzielnie, wybierz swoją nazwę na górze dowolnej strony, a potem **Wyloguj się**.

## Kody uwierzytelniające

Panel prosi o nowy kod, zanim coś zniszczy albo da komuś trwały dostęp, na przykład przed usunięciem witryny albo dodaniem klucza SSH. Dzięki temu nikt nie zrobi tego na komputerze pozostawionym bez wylogowania.

Każdy kod działa raz. Jeśli jeden posłużył właśnie do zalogowania, poczekaj do 30 sekund, aż aplikacja pokaże następny. Jeśli panel nie przyjmuje żadnego kodu, sprawdź zegar w telefonie: musi iść dobrze.

Zamiast kodu z aplikacji możesz wpisać jeden ze swoich dziesięciu kodów odzyskiwania. Każdy z nich też działa raz. Jeśli masz [klucz dostępu](#passkeys), nie potrzebujesz kodu: wybierz **Potwierdź kluczem dostępu** pod polem.

### Nowe kody odzyskiwania

Strona **Konto** mówi, ile kodów odzyskiwania Ci zostało, i ostrzega, gdy są trzy lub mniej. Dziesięć nowych może Ci dać tylko root, razem ze wszystkim innym, co Cię wpuszcza. Zrób to więc, zanim zużyjesz ostatni, i miej pod ręką aplikację uwierzytelniającą:

1. Wykonaj na serwerze to polecenie, ze swoim loginem:

   ```sh
   sudo simple-panel user reset LOGIN
   ```

2. Otwórz link, który wypisze polecenie, wybierz hasło, dodaj panel ponownie do aplikacji i zapisz kody.
3. Usuń poprzedni wpis w aplikacji. Jeśli na koncie były [klucze dostępu](#passkeys), dodaj je ponownie: zniknęły, a Twoje sesje się zakończyły.

## Klucze dostępu

Dzięki kluczowi dostępu logujesz się odciskiem palca, twarzą albo kodem PIN urządzenia, zamiast loginem, hasłem i kodem. Przechowuje go Twoje urządzenie, menedżer haseł albo sprzętowy klucz bezpieczeństwa. Strona, która tylko udaje panel, nic z nim nie zrobi.

1. Zaloguj się i otwórz stronę **Konto**.
2. Pod swoimi kluczami dostępu wybierz **Dodaj klucz dostępu**. Wpisz nazwę, po której go poznasz, na przykład `iPhone`, swoje hasło i nowy kod, a potem wybierz przycisk **Dodaj klucz dostępu**.
3. Wybierz **Utwórz klucz dostępu** i zrób to, o co poprosi przeglądarka.

Od tej chwili strona logowania ma przycisk **Zaloguj się kluczem dostępu**. Jeśli jest [hasło przed panelem](#a-password-in-front-of-the-panel), przeglądarka nadal pyta najpierw o nie.

Wszędzie, gdzie panel prosi o kod, jest też przycisk **Potwierdź kluczem dostępu**. Potwierdza dokładnie to, co mówi strona, z tym, co jest na niej wpisane, i nic więcej. Masz na to pięć minut. Jeśli strona nie mówi jeszcze, co się stanie, najpierw to pokaże, a wtedy wybierz przycisk jeszcze raz. Nowe hasło do konta wymaga także obecnego. Tylko dodania nowego klucza dostępu nie można potwierdzić innym kluczem dostępu, zobacz niżej.

Twoje hasło, kody i kody odzyskiwania działają dalej, więc ich nie wyrzucaj: to one Cię wpuszczą, jeśli stracisz klucz dostępu.

Nowy klucz dostępu zawsze wymaga hasła i kodu, a inny klucz dostępu ich nie zastąpi, bo to trwały sposób wejścia: nikt nie doda własnego klucza na komputerze pozostawionym bez wylogowania.

Klucze dostępu potrzebują trzech rzeczy:

- **Domeny panelu.** Nie działają pod adresem IP ani na innym porcie niż 443, który przekazuje coś przed serwerem, a każdy działa tylko w domenie, w której powstał. Jeśli [nadasz panelowi inną domenę](#another-domain), zaloguj się tam hasłem i kodem, dodaj nowe klucze dostępu i usuń stare.
- **Certyfikatu, któremu ufa przeglądarka.** Jeśli przeglądarka ostrzega przed certyfikatem, poczekaj, aż panel dostanie certyfikat z Let's Encrypt.
- **JavaScriptu** i aktualnej przeglądarki.

Kto może odblokować to, co przechowuje Twój klucz dostępu, może zalogować się jako Ty. Klucz dostępu w menedżerze haseł jest na wszystkich jego urządzeniach, a na liście w panelu ma wtedy napis **Na kilku urządzeniach**. Konto może mieć 20 kluczy dostępu.

Aby któryś usunąć, wybierz **Usuń** na stronie **Konto** i potwierdź to kodem albo kluczem dostępu. To wylogowuje też każdego, kto zalogował się nim gdzie indziej. Potem usuń klucz dostępu także z menedżera haseł, bo inaczej nadal będzie go podpowiadać.

Jeśli panel mówi, że licznik klucza dostępu nie wzrósł, ktoś może mieć jego kopię. Niektóre sprzętowe klucze bezpieczeństwa liczą swoje podpisy, a panel pamięta ostatnią liczbę. Tym razem liczba nie była większa, więc ostatni podpis mógł pochodzić z innego klucza. Lista na stronie **Konto** mówi wtedy **Może istnieć kopia**. Usuń ten klucz dostępu i utwórz inny, z innym kluczem sprzętowym.

### Utracone urządzenie

Jeśli urządzenie z jednym z Twoich kluczy dostępu zginęło albo zostało skradzione, od razu zrób to na innym:

1. Zaloguj się hasłem i kodem, a jeśli nie masz też aplikacji, kodem odzyskiwania.
2. Na stronie **Konto** usuń klucz dostępu tego urządzenia. Jeśli jest w menedżerze haseł, najpierw zablokuj w nim to urządzenie: ten klucz dostępu jest też na Twoich pozostałych urządzeniach.
3. Na tej samej stronie zmień hasło. To kończy sesje, które otwarto tam kodem.

### Klucz dostępu, którego nie znasz

Ktoś był zalogowany jako Ty i miał Twoje hasło oraz kod.

1. Wykonaj na serwerze `sudo simple-panel user reset LOGIN`, od razu otwórz link i przejdź przez wszystkie kroki do końca. Dopiero wtedy znikają wszystkie klucze dostępu konta i wszystkie jego sesje, a Ty dostajesz nowe hasło, nowy wpis w aplikacji i nowe kody odzyskiwania. Sama zmiana hasła zostawia klucze dostępu.
2. W dzienniku zdarzeń na stronie **Serwer** poszukaj `passkey.add` oraz `with the passkey` z nazwą klucza: zobaczysz, co nim zrobiono i z jakiego adresu.
3. Jeśli jest [hasło przed panelem](#a-password-in-front-of-the-panel), zmień także je.

Jeśli przywrócisz kopię zapasową samego panelu, wrócą klucze dostępu, które usunięto po jej utworzeniu. Przejrzyj wtedy listę.

## Twoje konto

Strona **Konto**, którą otworzysz, wybierając swoją nazwę na górze, mówi, ile kodów odzyskiwania Ci zostało i ile innych Twoich sesji jest otwartych, na przykład na innym komputerze. Zmienisz na niej hasło, znajdziesz swoje klucze dostępu i listę wszystkich kont. Każdy z tej listy może zrobić w panelu wszystko.

Aby zmienić hasło, wybierz obok niego **Zmień**. Twoje inne sesje się wtedy kończą, a klucze dostępu zostają.

Panel jest po angielsku, czesku, francusku, hiszpańsku, niderlandzku, niemiecku, polsku, turecku, ukraińsku, włosku i portugalsku (w odmianie brazylijskiej i europejskiej): w tym języku, o który prosi Twoja przeglądarka, a jeśli nie prosi o żaden z nich, po angielsku. Jego dokumentacja jest po angielsku i po polsku, a w pozostałych językach dostajesz angielskie strony. Aby na swoim koncie mieć zawsze ten sam, wybierz **Zmień** obok pozycji **Język**. O języku strony logowania zawsze decyduje przeglądarka, a komunikaty serwera, logi operacji i maile są zawsze po angielsku.

Nowe hasło kończy też kopię sesji, w której jesteś. Przeglądarka zamknięta bez wylogowania liczy się jako inna sesja jeszcze najwyżej przez godzinę. Jeśli nie wiesz, skąd wzięła się któraś sesja, być może ktoś zalogował się jako Ty: miał wtedy Twoje hasło i kod albo jeden z Twoich kluczy dostępu. Nowe hasło kończy jego sesję, ale nie usuwa żadnego klucza dostępu, więc zrób to, co opisuje [Klucz dostępu, którego nie znasz](#a-passkey-that-you-do-not-know).

Jeśli jesteś w panelu, a on mówi, że nie udało się zbyt wiele prób, choć żadnej nie było z Twojej strony, ktoś ma kopię Twojej sesji. Wybierz **Wyloguj się**, co kończy ją także dla niego. Potem zaloguj się ponownie i zmień hasło.

Konto może dodać, zresetować albo usunąć tylko root, na serwerze. Inaczej ktoś, kto przejął sesję, mógłby utworzyć sobie konto, które zostanie.

```sh
sudo simple-panel user list
sudo simple-panel user add LOGIN
sudo simple-panel user delete LOGIN
```

`user add` wypisuje link, który działa raz, przez 30 minut. Daj go tylko osobie, dla której jest przeznaczony. Jeśli jest hasło przed panelem, potrzebuje ona także jego.

Gdy usuniesz konto, jego właściciel nadal zna hasło przed panelem, jeśli takie jest, oraz hasła baz danych i witryn, które widział. Zostają też klucze SSH, które dodał. Zmień te hasła i usuń te klucze.

## Utracony dostęp

Wykonaj te polecenia na serwerze, w sesji SSH jego administratora.

- **Nie znasz hasła przed panelem albo jego nazwy użytkownika.** Po tym poleceniu serwer nie pyta już o żadne. Potem zaloguj się jak zawsze i [ustaw nowe](#a-password-in-front-of-the-panel):

  ```sh
  sudo simple-panel access off
  ```

- **Nie znasz własnego hasła albo nie masz ani aplikacji, ani kodów odzyskiwania.** To polecenie wypisuje link, pod którym wybierzesz nowe hasło i ponownie skonfigurujesz aplikację. Gdy go użyjesz, znikną też klucze dostępu tego konta:

  ```sh
  sudo simple-panel user reset LOGIN
  ```

- **Brakuje Ci tylko telefonu.** Zaloguj się kodem odzyskiwania. Jeśli w telefonie był klucz dostępu, [usuń go](#a-lost-device). Aby podłączyć inny telefon, wykonaj polecenie powyżej, które daje Ci też nowe kody odzyskiwania.
- **Domena panelu nigdzie już nie prowadzi.** Otwórz zamiast niej [adres serwera](#where-the-panel-answers), na przykład `https://192.0.2.7/`. Klucz dostępu tam nie działa, a hasło z kodem tak.
- **Przeglądarka odrzuca domenę z powodu certyfikatu.** Nie daje wtedy przejść dalej. Najpierw wykonaj `sudo simple-panel setup`, które odnawia certyfikat albo mówi, co przeszkadza. Tylko jeśli powie, że certyfikatu nie da się odnowić, otwórz adres serwera, jak wyżej, i zaakceptuj tam ostrzeżenie. Jeśli z certyfikatem wszystko jest w porządku, ktoś może stać między Tobą a serwerem: nie loguj się z tej sieci.
- **Przeglądarka pokazuje „403 Forbidden”.** Z panelem mogą połączyć się tylko niektóre adresy, a Twój się zmienił. To polecenie znów dopuszcza wszystkich do logowania, a Ty możesz potem [zezwolić na nowy adres](#letting-only-some-addresses-in):

  ```sh
  sudo simple-panel access allow --any
  ```

- **Panel każe Ci czekać po błędnych hasłach.** Po pięciu błędnych hasłach nikt przez 15 minut nie zaloguje się hasłem z Twojego adresu ani, skądkolwiek, na Twoje konto. Przeglądarka, z której logowano się w ciągu ostatnich 90 dni i po ostatniej zmianie hasła, ma własne pięć prób, a [klucz dostępu](#passkeys) działa dalej.
- **SSH nie odpowiada po błędnych hasłach.** Po pięciu nieudanych logowaniach w ciągu dziesięciu minut nie można połączyć się z nim z Twojego adresu przez godzinę. Z witrynami i panelem można. Poczekaj albo zaloguj się przez SSH z innej sieci, na przykład przez telefon. Pierwsze polecenie wymienia zablokowane adresy, a drugie odblokowuje Twój:

  ```sh
  sudo fail2ban-client banned
  sudo fail2ban-client unban ADDRESS
  ```

- **SSH nie odpowiada z nowego adresu.** Być może mogą się z nim łączyć tylko niektóre adresy. Panel nadal działa: zmień tam, [kto łączy się przez SSH](firewall.md#who-reaches-ssh).
- **Panel mówi, że nie udało się zbyt wiele prób, choć żadnej nie było z Twojej strony.** Ktoś inny zgaduje hasła do Twojego loginu, więc przez 15 minut nikt nie może zalogować się na niego hasłem, a on może to powtarzać. Nie dotyczy to przeglądarki, z której logowano się w ciągu ostatnich 90 dni i po ostatniej zmianie hasła, ani [klucza dostępu](#passkeys). Jeśli nie masz ani jednego, ani drugiego, na przykład na nowym urządzeniu, wykonaj na serwerze `sudo simple-panel user reset LOGIN`: przeglądarka, w której otworzysz ten link, jest od razu znana. Na dobre kończy to [hasło przed panelem](#a-password-in-front-of-the-panel), nowe, jeśli zna on obecne, albo [wpuszczanie tylko niektórych adresów](#letting-only-some-addresses-in).
- **SSH Cię nie wpuszcza, bo nie masz już klucza.** Zobacz [Utracony klucz](#a-lost-key).

## Klucze administratora

Panel nie zarządza kluczami, którymi logujesz się jako administrator serwera. Są w pliku `~/.ssh/authorized_keys` tego użytkownika, po jednym w wierszu.

**Dodaj drugi klucz już teraz,** z innego komputera albo taki, który trzymasz w menedżerze haseł. Zaloguj się jako administrator i wykonaj to polecenie, ze swoim kluczem publicznym zamiast tego przykładowego:

```sh
echo 'ssh-ed25519 AAAA... me@laptop' >> ~/.ssh/authorized_keys
```

Użyj `>>`, a nie `>`, które usunęłoby pierwszy klucz. Wypróbuj nowy klucz w drugim terminalu, zanim zamkniesz ten.

Aby odebrać dostęp któremuś kluczowi, otwórz plik poleceniem `nano ~/.ssh/authorized_keys` i usuń jego wiersz.

### Inne hasło awaryjne

Gdy SSH nie przyjmuje już haseł, to hasło działa tylko w konsoli u Twojego dostawcy. Dopóki możesz się zalogować, to polecenie ustawia Ci nowe:

```sh
sudo passwd "$USER"
```

### Utracony klucz

1. Na swoim komputerze utwórz nową parę kluczy poleceniem `ssh-keygen -t ed25519`.
2. Otwórz konsolę serwera u swojego dostawcy i zaloguj się jako administrator hasłem awaryjnym. Jeśli go nie masz, skorzystaj z tego, co dostawca oferuje do ustawienia hasła roota albo uruchomienia systemu ratunkowego. Potem, jako root, poleceniem `passwd NAME` ustawisz nowe hasło administratora: wpisz jego nazwę zamiast `NAME`.
3. Jeśli w konsoli można wklejać, dodaj nowy klucz publiczny tak jak wyżej i przejdź do kroku 5.
4. Jeśli nie można, niech klucz przeniesie na serwer panel. Dodaj go do dowolnej witryny na zakładce **SSH**, pod nazwą `newkey`. Potem wpisz w konsoli to polecenie, które go stamtąd kopiuje:

   ```sh
   sudo grep -rh ' newkey$' /etc/ssh/authorized_keys.d >> ~/.ssh/authorized_keys
   ```

   Na koniec usuń klucz z witryny, jeśli nie jest Ci tam potrzebny.
5. Zaloguj się przez SSH nowym kluczem. Potem usuń wiersz utraconego klucza z `~/.ssh/authorized_keys`, aby nie mógł go użyć nikt, kto go znajdzie, i usuń go także na zakładce **SSH** swoich witryn.

## Hasło przed panelem

Nowy serwer pokazuje logowanie każdemu, kto może połączyć się z panelem. Możesz sprawić, że nginx najpierw zapyta o nazwę użytkownika i hasło. Bez nich nikt nie zobaczy wtedy niczego z panelu, a błąd w samym logowaniu mógłby wykorzystać tylko ktoś, kto je zna. Są takie same dla wszystkich kont.

1. Otwórz stronę **Serwer** i wybierz **Zmień** obok pozycji **Hasło przed panelem**.
2. Wpisz nazwę użytkownika, którą trudno odgadnąć, hasło o długości co najmniej 12 znaków i kod, a potem wybierz **Wymagaj hasła**. Zapisz nazwę i hasło w swoim menedżerze haseł: hasła nie można później wyświetlić.
3. Przeglądarka zapyta o nie w ciągu kilku sekund. Załaduj ponownie strony panelu otwarte gdzie indziej, bo inaczej będą dalej wysyłać to, co miały.

Aby je zmienić, zrób to samo jeszcze raz. Jeśli zostawisz pole **Nowe hasło** puste, zostaje obecne. Aby usunąć hasło, wybierz tam **Usuń hasło**. Razem z nim znika lista [adresów, które nie są o nie pytane](#addresses-that-are-not-asked-for-it). Na serwerze to samo robi `sudo simple-panel access off`, także gdy nikt już nie zna hasła.

### Adresy, które nie są o nie pytane

Jeśli często łączysz się z tych samych adresów, na przykład z domu i z biura, wpisz je w tym samym formularzu w polu **Te adresy nie są o nie pytane**. Stamtąd trafiasz od razu do logowania w panelu, a wszyscy inni są najpierw pytani o hasło przed nim. Twoje własne hasło i kod są potrzebne wszędzie.

- Możesz wpisać kilka adresów i zakresów, na przykład `192.0.2.7`, `198.51.100.0/24` albo `2001:db8:1:2::/64`. Formularz mówi, którego teraz używasz. W przypadku IPv6 jest to zakres Twojego łącza, bo reszta adresu się zmienia.
- Kto ma ten sam adres co Ty, też nie jest pytany. Nie wpisuj adresów sieci publicznych.
- Gdy później dodasz adres, formularz powie o tym, zanim przyjmie kod.

Ta lista nie ma nic wspólnego z `sudo simple-panel access allow`, które w ogóle dopuszcza do panelu tylko niektóre adresy.

Jeśli nazwa panelu jest w Cloudflare, zostaw proxy wyłączone („DNS only”): panel widzi za nim tylko adresy Cloudflare, więc jedno i drugie nie działa, a błędne hasła obcych mogą zablokować także Ciebie.

Jeśli zawsze łączysz się z tych samych adresów, wpuść tylko je, jak mówi następna część. To lepiej zatrzymuje obcych niż jeszcze jedno hasło, a możesz mieć jedno i drugie.

## Wpuszczanie tylko niektórych adresów

Jeśli zawsze łączysz się z tych samych adresów, nikt inny nie musi mieć dostępu do panelu. Podaj je wszystkie w jednym poleceniu, bo zastępuje ono poprzednią listę:

```sh
sudo simple-panel access allow 192.0.2.7 2001:db8::/32
```

Wszyscy inni dostają błąd, zanim padnie jakiekolwiek pytanie. To polecenie znów wpuszcza wszystkich:

```sh
sudo simple-panel access allow --any
```

## Gdzie odpowiada panel

Panel ma port 443, tak jak witryny. Odpowiada w dwóch miejscach:

- **Pod swoją domeną,** na przykład `https://panel.example.com/`. Żadna witryna nie może mieć tej nazwy.
- **Pod adresem serwera,** na przykład `https://192.0.2.7/`. Dzięki temu wejdziesz także wtedy, gdy coś jest nie tak z DNS. Przeglądarka tam ostrzega, bo certyfikat nie jest wystawiony na ten adres.

Przeglądarka, która raz otworzyła domenę z zaufanym certyfikatem, przez 30 dni wchodzi tam tylko przez `https` i nie pozwala pominąć ostrzeżenia. Co zrobić, gdy certyfikat wygasł, mówi [Utracony dostęp](#lost-access). Dotyczy to każdego portu domeny: Twój własny program bez `https`, na przykład `http://panel.example.com:8080`, potrzebuje innej nazwy albo otwieraj go pod adresem serwera.

Nie odpowiada samemu serwerowi: ani witrynie, która na nim działa, ani tunelowi przez SSH. Ktoś, kto włamał się do witryny, nie może więc próbować logowania od środka, nawet jeśli z panelem mogą połączyć się [tylko niektóre adresy](#letting-only-some-addresses-in). Nie dotyczy to serwera, którego [publiczny adres jest u dostawcy](security.md#what-remains): nie wpuszczaj wtedy tego adresu.

## Inna domena

```sh
sudo simple-panel domain panel.example.com
```

To polecenie nadaje panelowi inną domenę. Jeśli prowadzi ona na ten serwer, panel dostaje dla niej certyfikat z Let's Encrypt. Panel nadal odpowiada też pod [adresem serwera](#where-the-panel-answers). [Klucze dostępu](#passkeys), które powstały w innej domenie, w nowej nie działają.

## Polecenia na serwerze

Większość rzeczy robisz w przeglądarce. Tylko root na serwerze decyduje o nowych kontach, o tym, które adresy mogą połączyć się z panelem, o SSH samego serwera, mailach o problemach oraz o tym, gdzie są kopie zapasowe i jak długo zostają:

| Polecenie | Co robi |
|---|---|
| `sudo simple-panel setup` | uruchamia instalator jeszcze raz i naprawia serwer |
| `sudo simple-panel status` | mówi, co wymaga uwagi, zobacz [Stan w wierszu poleceń](status.md) |
| `sudo simple-panel ssh confirm` | wyłącza logowanie przez SSH hasłem i jako root, chyba że administratorem jest root |
| `sudo simple-panel domain NAME` | nadaje panelowi inną domenę |
| `sudo simple-panel access off` | usuwa [hasło przed panelem](#a-password-in-front-of-the-panel), na przykład gdy nikt go już nie zna |
| `sudo simple-panel access allow ADDRESS` | dopuszcza do panelu tylko te adresy; `--any` znów dopuszcza wszystkie |
| `sudo simple-panel user add LOGIN` | wypisuje link do nowego konta; także `reset`, `delete` i `list` |
| `sudo simple-panel site delete DOMAIN` | usuwa witrynę po ostatniej kopii zapasowej, gdy wpiszesz jej nazwę; `--yes` dla skryptów |
| `sudo simple-panel site reload DOMAIN` | sprawia, że PHP i programy witryny używają jej nowych plików, zobacz [Wdrożenia](deployment.md#why-the-reload-comes-last) |
| `sudo simple-panel program list DOMAIN` | pokazuje [programy](programs.md) witryny; także `stop`, `start` i `restart` z domeną i nazwą programu |
| `sudo simple-panel nginx reload` | testuje konfigurację nginx, także [Twoje własne dyrektywy](own-settings.md), i sprawia, że nginx jej używa |
| `sudo simple-panel telemetry` | mówi, czy PHP może zgłaszać swoją wersję; `allow` i `block` to zmieniają, zobacz [niżej](#what-php-reports) |
| `sudo simple-panel notify ...` | `setup`, `show`, `test` i `off`, zobacz [Powiadomienia mailem](notifications.md) |
| `sudo simple-panel backup ...` | `setup`, `forget-remote`, `run`, `list`, `restore`, `retention`, `limit` i `unlock`, zobacz [Kopie zapasowe](backups.md) |
| `sudo simple-panel version` | pokazuje wersję panelu |

## Co zgłasza PHP

PHP z [packages.sury.org](https://packages.sury.org/php/) przy każdym uruchomieniu zgłasza swoją wersję autorowi tych pakietów, w każdej witrynie osobno. Zgłoszenie to małe, zaszyfrowane zapytanie DNS z nazwą i wersją pakietu oraz czasem. W odpowiedzi może przyjść ostrzeżenie o luce bezpieczeństwa, które PHP zapisuje w logu systemowym. To może się przydać i pomaga autorowi, na którego pracy opierają się wszystkie witryny na tym serwerze. PHP nie pyta jednak o zgodę i nie ma takiego ustawienia, więc panel zostawia tę decyzję Tobie.

Dopóki na to nie zezwolisz, te zgłoszenia zatrzymuje na serwerze jeden wiersz w `/etc/hosts`. Jest tam, zanim zostanie zainstalowane pierwsze PHP. Bez odpowiedzi PHP działa tak samo, a jego aktualizacje od tego nie zależą.

```sh
sudo simple-panel telemetry
sudo simple-panel telemetry allow
sudo simple-panel telemetry block
```

Pierwsze polecenie mówi, jak jest teraz, drugie zezwala na zgłoszenia, a trzecie znów je zatrzymuje. PHP uwzględnia zmianę przy następnym uruchomieniu albo przeładowaniu. Aby stało się to od razu, wykonaj `simple-panel site reload` w sesji SSH każdej witryny albo uruchom ponownie jej PHP na stronie **Serwer** w części **Usługi**.

- **Niektórzy dostawcy zapisują `/etc/hosts` od nowa przy każdym uruchomieniu serwera.** Panel przywraca ten wiersz, gdy się uruchamia, kilka minut później, a potem co sześć godzin. PHP, które uruchomi się wcześniej, może wysłać zgłoszenie.
- **Jeśli masz własny wiersz dla `telemetry.sury.org`,** zostaje on bez zmian i to on decyduje, a panel nie dodaje swojego.
- **Jeśli na tym serwerze działa Twój własny serwer DNS** i odpowiada pod `127.0.0.1`, to on dostaje te zgłoszenia i może przekazać je dalej. Ustaw go tak, aby odrzucał nazwę `telemetry.sury.org` i wszystko poniżej niej.
- **Jeśli `/etc/hosts` jest dowiązaniem albo punktem montowania, albo nie można go zmienić,** panel go nie rusza i o tym mówi. Możesz dodać ten wiersz samodzielnie.
- **Na nowym serwerze ten wiersz jest od początku,** także po [odzyskaniu](recovery.md#after-a-recovery). Jeśli zgłoszenia były dozwolone, zezwól na nie tam ponownie.
- **Bez panelu:** wiersz zostaje, gdy usuniesz pakiet `simple-panel`. Jeśli usuniesz pakiet razem z konfiguracją (purge), znika też ten wiersz. Jeśli zgłoszenia były dozwolone, w obu przypadkach zostaje to zapamiętane w `/etc/simple-panel`.
