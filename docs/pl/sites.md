# Witryny

Witryna to domena z własnym katalogiem na serwerze. Każda witryna ma własnego użytkownika systemowego, a jeśli potrzebuje PHP, to także własne PHP. Dzięki temu żadna nie może czytać plików innej.

## Dodawanie witryny

1. Skieruj DNS domeny na serwer. Możesz to zrobić także później, ale do tego czasu przeglądarki ostrzegają przed certyfikatem witryny.
2. Otwórz **Witryny** i wybierz **Dodaj witrynę**.
3. Wpisz domenę. Dla domeny takiej jak `example.com` panel proponuje, że witryna będzie odpowiadać też pod `www.example.com`. Kolejne nazwy wpisz w polu **Inne nazwy (opcjonalnie)**, które się rozwija.
4. Wybierz, czym jest witryna (zobacz niżej), a potem **Utwórz witrynę**. Wiersz pod rodzajami mówi, którą wersję PHP dostanie witryna i który katalog zobaczą odwiedzający. Rozwiń go, aby to zmienić.
5. Zakładka **Przegląd** witryny mówi, co zrobić dalej: dodać swój klucz SSH, skopiować pliki i utworzyć bazę danych, jeśli witryna jej potrzebuje.

Nowa witryna ma dostęp do internetu, swoich baz danych i witryn na tym serwerze, a tutaj do niczego więcej. Jeśli jej aplikacja korzysta z czegoś jeszcze na tym serwerze albo w sieci prywatnej, na przykład z serwera poczty lub PostgreSQL, [zezwól na to](#an-application-that-needs-more), zanim ją wypróbujesz.

Domeny witryny nie można zmienić, bo od niej pochodzą nazwy jej użytkownika i katalogu. Jeśli potrzebujesz innej, dodaj nową witrynę i skopiuj do niej pliki i bazę danych.

### Rodzaje witryn

- **Aplikacja PHP:** pasuje do większości kodu w PHP.
- **WordPress:** ustawienia dopasowane do WordPressa. Pliki PHP wśród przesłanych plików nigdy się nie uruchamiają. Samego WordPressa panel nie instaluje, zobacz [WordPress](wordpress.md).
- **Laravel:** PHP, które uruchamia się tylko przez `index.php`, zobacz [Laravel](laravel.md).
- **Pliki statyczne:** HTML, obrazy i inne pliki. Nic nie jest wykonywane.
- **Odwrotne proxy:** przekazuje żądania do programu albo do innego serwera.

### Katalog publiczny

Odwiedzający widzą tylko to, co jest w katalogu publicznym witryny. Jest nim `public`, chyba że to zmienisz. Konfiguracja, kopie zapasowe i wszystko inne, co prywatne, powinno leżeć obok niego, a nie w nim.

Serwer WWW nigdy nie udostępnia ukrytych plików, takich jak `.env`, ani kodu źródłowego PHP. Pliki o nazwie `.htaccess` nie działają, bo są przeznaczone dla innego serwera WWW. To, czego z nich potrzebujesz, możesz zapisać jako przekierowania albo jako [własne dyrektywy](own-settings.md#directives-for-nginx).

### Odwrotne proxy

W polu **Przekazuj żądania do** wpisz, dokąd mają trafiać żądania: protokół, host i port, na przykład `http://127.0.0.1:3000`. WebSockety też działają, a przesyłany plik może mieć do 100 MB.

Aplikacja na tym serwerze musi działać jako osobna usługa, którą konfigurujesz jako root. PHP, zadania crona, programy i sesje SSH witryny nie mogą wybrać portu, na którym chcą nasłuchiwać: `npm start` albo `npm run dev` kończy się tam błędem `listen EPERM`. Niech aplikacja nasłuchuje pod adresem `127.0.0.1`, na porcie poniżej 32768, bo wyższe system zwykle przydziela każdemu programowi, który o jakiś poprosi. Witryna na tym serwerze, której [sieć jest otwarta](#what-a-site-reaches), może połączyć się z aplikacją bezpośrednio, z pominięciem hasła jej witryny.

Celem nie może być adres, pod którym chmura wydaje tajne dane serwera, taki jak `169.254.169.254`: odwiedzający mogliby je tam przeczytać. Nie może nim być też `168.63.129.16`, gdzie Azure mówi swoim serwerom, co mają robić. Jeśli celem jest nazwa, panel tego nie sprawdza, bo jej właściciel może w każdej chwili zmienić, dokąd ona prowadzi, także na adres na tym serwerze albo w jego sieci. Używaj więc tylko nazw, którym ufasz.

Jeśli cel ma `https`, jego certyfikat musi być ważny. Włącz **Akceptuj każdy certyfikat** tylko dla celu, któremu ufasz i który nie ma ważnego certyfikatu.

## Przegląd witryny

Zakładka **Przegląd** od razu mówi, czy z witryną wszystko dobrze. **Na serwerze** ma jedno określenie dla całej witryny, a pod nim wiersz dla każdej zakładki z tym, co ona mówi. Wiersz prowadzi do swojej zakładki, gdzie są szczegóły i przyciski.

Na telefonie zakładki witryny są zwinięte do jednego wiersza z nazwą bieżącej. Dotknij go, aby zobaczyć pozostałe.

Jeśli coś nie działa albo nie ma pewności, określenie dotyczy najgorszego z tego, co mówią witryna i jej zakładki, a zdania obok wymieniają te zakładki.

- **„W porządku”:** serwer ma te same ustawienia co panel, a na żadnej zakładce nic na Ciebie nie czeka.
- **„W porządku, z ostrzeżeniem”:** to samo, ale serwer ma do witryny uwagę, która jest poniżej.
- **„Wyłączona”:** witryna jest wyłączona zgodnie z Twoim ustawieniem i nic innego na Ciebie nie czeka.
- **„Coś nie działa”:** na przykład zadanie crona się nie udało albo program nie działa.
- **„Do sprawdzenia”:** o ile wiadomo, wszystko działa, ale na którejś zakładce coś na Ciebie czeka, na przykład certyfikat, który wkrótce się kończy.
- **„Nie ma pewności”:** serwer nie mógł powiedzieć, jaki jest stan czegoś.
- **„Nie wszystko sprawdzono na czas”:** serwer był zajęty i w ciągu kilku sekund nie odpowiedział na wszystko. To nie jest problem witryny. Załaduj stronę ponownie za chwilę. Jeśli zabrakło tylko odpowiedzi o miejscu na dysku, mówi o tym sam ten wiersz.
- **„Jeszcze nie wszystko gotowe”:** coś jest w toku albo dopiero nastąpi, na przykład pierwsza kopia zapasowa nowej witryny.
- **„Nie wiadomo”:** serwer nie odpowiedział na pytanie o samą witrynę. To, co panel wie bez niego, nadal tam jest.
- **„Wymaga uwagi” i „Niekompletna”:** zmiana witryny została przerwana albo nie dobiegła końca. Strona mówi, co zrobić.
- **„Brak”:** serwer nie ma tej witryny. Strona mówi, jak ją odzyskać.
- **„Przywrócona” i „Nieprzejęta”:** panel nie ma jeszcze ustawień witryny i mówi dlaczego.
- **„Zmieniona”:** ktoś zmienił pliki witryny na serwerze albo ma ona tam inne ustawienia niż w panelu. Strona mówi, co się różni, a **Zastosuj ponownie ustawienia** to naprawia.
- **„Jak przed operacją”:** ostatnia operacja się nie udała albo została przerwana. Obok jest napisane, co to znaczy dla witryny.

W witrynach z PHP panel sprawdza też gniazdo, przez które nginx przekazuje żądania do PHP. Jeśli gniazda brakuje albo zmieniły się jego uprawnienia, ponowne zastosowanie ustawień uruchamia ponownie PHP tej witryny i tworzy gniazdo od nowa. Jeśli w jego miejscu jest inny plik albo katalog ma nieoczekiwane uprawnienia, panel przerywa i prosi o sprawdzenie tego na serwerze.

**Miejsce na dysku** mówi, ile zajmuje witryna, zobacz [Co zajmuje miejsce na dysku](server.md#what-takes-space-on-the-disk). Niżej są adresy, katalog publiczny oraz katalogi i użytkownik witryny. Dopóki operacja witryny się nie zakończy, strona czeka na nią, zanim zapyta serwer.

W sesji SSH witryny polecenie `simple-panel status` pokazuje jej stan bez panelu, zobacz [Twoja własna witryna](status.md#your-own-site).

Jeśli ktoś ręcznie zmienił pliki konfiguracji witryny, panel to pokazuje i nie rusza tych plików. Ale cokolwiek zapiszesz w ustawieniach witryny, zapisuje je od nowa i wtedy te zmiany przepadają. Zmiany, które mają zostać, wpisz jako [własne dyrektywy](own-settings.md#directives-for-nginx).

## Zmienianie witryny

Na zakładce **Ustawienia** zmienisz inne nazwy, to, czym jest witryna, jej wersję PHP i katalog publiczny. Żadne pliki nie są przy tym przenoszone ani usuwane. **Zmień** obok rodzaju pokazuje inne rodzaje. Gdy wybierzesz **Zapisz i zastosuj**, następna strona mówi, co zmiana przerywa i co otwiera, a jeśli coś otwiera, prosi o kod. Inna wersja PHP uruchamia też ponownie [programy](programs.md) witryny, oprócz tych, które nie mają nic wspólnego z jej kodem. Nowa konfiguracja jest najpierw testowana, a jeśli serwer ją odrzuci, witryna działa dalej tak jak przedtem.

### Wyłączanie witryny

Usuń zaznaczenie pola **Witryna jest włączona** i wybierz **Zapisz i zastosuj**. Jeśli nic więcej nie zmieniasz, dzieje się to od razu, bez pytania i bez kodu, także gdy agent serwera akurat nie odpowiada: wtedy stanie się to, gdy tylko znów odpowie. Jeśli zmieniasz też coś innego, następna strona pyta o wszystko razem. Witryna zachowuje pliki, ale każdy odwiedzający dostaje błąd (status 503), a jej PHP i zadania crona się zatrzymują. Jej [programy](programs.md) mają 30 sekund na dokończenie tego, co robią, a potem są przerywane. Jej Redis, jeśli go ma, działa dalej i zachowuje dane.

Klucze SSH witryny nadal pozwalają się zalogować. Jeśli ktoś się do niej włamał, usuń także klucze na zakładce **SSH**.

Serwer może mieć [sieć](#what-a-site-reaches) witryny bardziej zamkniętą, niż mówi panel, na przykład dlatego, że ktoś zamknął ją na serwerze. Wyłączenie witryny jej wtedy nie otwiera i nie otwiera jej też zmiana innych ustawień, dopóki witryna jest wyłączona. To samo dotyczy aplikacji za [odwrotnym proxy](#a-reverse-proxy), jeśli panel ma inną niż serwer. Różnicę pokazuje zakładka **Sieć**. **Zastosuj ponownie ustawienia** na zakładce Przegląd oraz włączenie witryny wprowadzają także sieć z panelu: mówią, co to otwiera, i wymagają kodu.

Ponowne włączenie witryny wymaga kodu. Strona, która o niego prosi, mówi, czym jest witryna, jakie ma nazwy, kto może ją otworzyć i z czym łączy się w sieci.

### Usuwanie witryny

Rozwiń ostatni wiersz zakładki **Ustawienia**, wpisz domenę i wybierz **Dalej**. Następna strona wymienia wszystko, co przepadnie, i mówi, jak długo zostanie ostatnia kopia zapasowa. Prosi o kod. To usuwa witrynę z jej plikami, logami, bazami danych, Redisem, zadaniami crona, programami i kluczami SSH.

Panel najpierw robi ostatnią kopię zapasową, a jeśli to się nie uda, niczego nie usuwa. Dopóki ta kopia istnieje, czyli przez 14 dni, chyba że ta liczba została zmieniona, możesz [odzyskać witrynę](backups.md#a-site-that-was-deleted) na stronie **Kopie zapasowe**. To polecenie usuwa witrynę na serwerze, bez ostatniej kopii:

```sh
sudo simple-panel site delete example.com --without-backup
```

Odzyskać można wtedy tylko to, co jest we wcześniejszej kopii. Panel ma witrynę na liście, dopóki nie usuniesz jej także tam.

## Kto może otworzyć witrynę

Na zakładce **Dostęp** możesz nie wpuszczać odwiedzających albo kierować ich gdzie indziej. Let's Encrypt zawsze może sprawdzić witrynę, bez względu na to, co jest tam ustawione.

**Kto może otworzyć witrynę** mówi, jak jest teraz na serwerze. „Nie ma pewności” pojawia się tam, gdy coś temu przeczy, na przykład ktoś zmienił pliki witryny na serwerze albo operacja jeszcze się nie zakończyła. Jeśli serwer ma inne ustawienia niż panel, obowiązują te z serwera, dopóki nie wybierzesz **Zapisz i zastosuj**.

### Przekierowania

W polu **Pojedyncze ścieżki** wpisz po jednym przekierowaniu w wierszu: starą ścieżkę, spację i nową ścieżkę lub adres.

```text
/old /new
/shop https://shop.example.com/
/sale /summer 302
```

Przekierowywana jest tylko dokładnie ta ścieżka, razem z tym, co następuje po `?`. Przeglądarki zapamiętują przekierowanie. Jeśli nie jest na stałe, dopisz na końcu `302`, jak w ostatnim wierszu. Witryna może mieć 100 przekierowań.

Pole poniżej kieruje odwiedzających ze wszystkich innych nazw na domenę witryny, na przykład z `www.example.com` na `example.com`. Trafiają tam na tę samą podstronę.

### Hasło do witryny

Gdy witryna ma hasło, przeglądarka pyta o nie, zanim pokaże cokolwiek poza przekierowaniami. Przydaje się to, gdy witryna nie jest jeszcze gotowa. W części **Hasło** rozwiń **Wymagaj hasła**, wpisz nazwę użytkownika, hasło o długości co najmniej 8 znaków i kod, a potem wybierz przycisk **Wymagaj hasła**. Panel nie może później pokazać tego hasła. **Usuń hasło** otwiera witrynę znów dla wszystkich. Jeśli panel napisze, że razem z nowym hasłem otwiera się coś jeszcze, przeczytaj to i wpisz hasło oraz nowy kod jeszcze raz.

Hasło nie zatrzymuje:

- Przekierowań, także tych z innych nazw na domenę witryny.
- Tego, co otwierają [Twoje własne dyrektywy](own-settings.md) nginx, na przykład przez `auth_basic off`.
- W przypadku odwrotnego proxy: każdego, kto łączy się z aplikacją za nim bezpośrednio. Może to być inna witryna na tym serwerze, której sieć jest otwarta, zobacz [Z czym łączy się witryna](#what-a-site-reaches).

Dopóki witryna nie ma zaufanego certyfikatu dla wszystkich nazw, odpowiada też przez http i ktoś po drodze może odczytać hasło. Zakładka o tym mówi.

### Zablokowane adresy

Kto wchodzi z adresu wpisanego w części **Zablokowane adresy**, dostaje błąd (status 403). Możesz wpisać do 500 adresów i zakresów, takich jak `198.51.100.0/24`.

### Cloudflare

Jeśli wszystkie nazwy witryny mają w Cloudflare włączone proxy, włącz **Odpowiadaj tylko odwiedzającym, którzy wchodzą przez Cloudflare**. Nikt nie ominie wtedy tamtejszej ochrony, łącząc się z serwerem bezpośrednio. Panel pokazuje, które nazwy jeszcze nie prowadzą do Cloudflare, bo pod nimi nikt nie mógłby otworzyć witryny.

Nie zatrzymuje to innych klientów Cloudflare: mogą wysyłać przez nie żądania do Twojego serwera, z pominięciem reguł Twojej strefy. Cloudflare ma na to Authenticated Origin Pulls z Twoim własnym certyfikatem, ale panel tego nie konfiguruje.

W Cloudflare wybierz dla SSL/TLS „Full (strict)”. Przy „Flexible” odwiedzający widzą tylko błąd o zbyt wielu przekierowaniach.

### HTTP/3

**Udostępniaj przez HTTP/3** przyspiesza witrynę przy słabym połączeniu, o ile ma ona certyfikat, któremu ufają przeglądarki. Zapora serwera ma otwarty potrzebny do tego port 443 dla UDP. Jeśli Twój dostawca też ma zaporę, otwórz ten port także tam.

## Z czym łączy się witryna

Programy witryny mogą łączyć się z innymi serwerami i z usługami na tym serwerze. Sieć nowej witryny jest zamknięta: witryna ma dostęp do tego, czego potrzebuje prawie każda, i do niczego więcej na tym serwerze ani w jego sieciach prywatnych. Dzięki temu ktoś, kto się do niej włamał, nie przejdzie z niej dalej do Twoich innych aplikacji i serwerów. Zakładka **Sieć** pokazuje, z czym witryna może się łączyć, i pozwala to zmienić.

Witryna sprzed wersji 0.5 jest otwarta i taka zostaje, dopóki jej [nie zamkniesz](#closing-the-network): może łączyć się ze wszystkim na tym serwerze i w jego sieciach prywatnych, także z aplikacją za inną witryną, z pominięciem jej hasła. To nie jest usterka i żadna aktualizacja nie zamyka witryn. Strona **Serwer** [zaleca](server.md#sites-that-reach-everything) zamknąć te, które są otwarte.

Zamknięta witryna ma dostęp tylko do:

- internetu
- swoich baz danych, pod adresem `127.0.0.1`
- witryn na tym serwerze, w tym siebie samej, przez TCP: program, który upiera się przy HTTP/3, a więc przy UDP, potrzebuje wyjątku na port 443
- serwerów nazw, także tych w sieci prywatnej
- tego, co jej własne programy otwierają dla siebie nawzajem na porcie wybranym przez system, jak robi to przeglądarka tworząca pliki PDF
- w przypadku odwrotnego proxy: aplikacji za nim, jeśli w polu **Przekazuj żądania do** jest adres albo `localhost`, a nie nazwa

Wszystko inne na tym serwerze jest odrzucane, na przykład serwer poczty, SSH, panel, kontenery, Redis uruchomiony przez Ciebie i aplikacje za innymi witrynami. Tak samo wszystko w sieciach prywatnych: `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, z którego korzysta Tailscale, i ich odpowiedniki dla IPv6. Dotyczy to PHP, zadań crona, programów i sesji SSH witryny, także gdy witryna jest wyłączona. Gniazdo, które jest plikiem, takie jak gniazdo PostgreSQL w `/run/postgresql`, nie należy do sieci: o tym, kto może je otworzyć, decydują jego uprawnienia.

**Aplikacja za odwrotnym proxy nie ma ograniczeń.** Nie jest częścią witryny i nic tutaj nie zamyka jej sieci: na tym serwerze jest osobną usługą, która ma dostęp do tego samego co przedtem. W takiej witrynie zamknięta sieć dotyczy tylko sesji SSH i zadań crona. Jeśli ktoś włamie się do aplikacji, zamknięta sieć witryny go nie powstrzyma. Jeśli tego potrzebujesz, ogranicz usługę aplikacji samodzielnie.

Na serwerze, który [nie zna takich reguł](server.md#the-rules-for-the-network), nie można zamknąć żadnej witryny. Nowa jest tam otwarta, strona mówi o tym, zanim zaczniesz, i wymaga to kodu.

### Aplikacja, która potrzebuje więcej

Aplikacja, którą tu przenosisz, może korzystać z usługi uruchomionej przez Ciebie na tym serwerze. W nowej witrynie takie połączenia są na początku odrzucane, zobacz, [jak to wygląda](#if-something-is-refused). Dlatego zaraz po utworzeniu witryny zezwól na jej zakładce **Sieć** na to, czego potrzebuje:

| Z czego korzysta | Na co zezwolić |
|---|---|
| Serwer poczty na tym serwerze, jako `localhost` albo `127.0.0.1` | Port 25 tego serwera albo 587, jeśli taki jest w ustawieniach aplikacji. Aplikacja musi sama wysyłać przez SMTP. `mail()` w PHP uruchamia program `sendmail`, a ten z serwera poczty takiego jak Postfix nie działa w witrynie. Zobacz [Maile](php.md#mails), [WordPress](wordpress.md#mails) i [Laravel](laravel.md#mails) |
| PostgreSQL na tym serwerze | Port 5432 |
| Redis uruchomiony przez Ciebie | Port 6379. [Redis z panelu](redis.md) niczego nie potrzebuje |
| Kontener na tym serwerze | Port, który publikuje |
| Baza danych albo inny serwer, na przykład pod `10.0.0.5`, lub w VPN | Ten adres z jego portem, jako sieć prywatna |
| Inna witryna na tym serwerze | Nic, jeśli aplikacja łączy się z nią przez jej domenę |
| Dostawca poczty, API albo inny serwer w internecie | Nic |

Te adresy są w ustawieniach aplikacji, często w `.env`, `wp-config.php` albo `config.php`. Najczęściej jako pierwszego brakuje maila o zapomnianym haśle, więc wypróbuj właśnie jego. Zakładka pokazuje, co zostało odrzucone, zobacz [Gdy coś jest odrzucane](#if-something-is-refused).

### Zamykanie sieci

Zakładka **Sieć** otwartej witryny ma część **Zamknij sieć**. Wymienia ona to, co wtedy przestanie działać: z czym witryna łączyła się w ciągu ostatnich 30 dni albo od uruchomienia serwera, a co zamknięta sieć odrzuca. Wybierz przycisk i przeczytaj pytanie, które mówi też, od kiedy panel to notuje. Witryna ma potem dostęp tylko do tego co każda zamknięta. Połączenia, które ma w tym momencie z tym, do czego traci dostęp, zostają przerwane. Odwiedzający niczego nie zauważą, chyba że sama witryna potrzebuje czegoś z listy.

Jeśli witryna potrzebuje czegoś z listy, zezwól na to na tej samej zakładce, gdy tylko sieć będzie zamknięta, zobacz [Gdy coś jest odrzucane](#if-something-is-refused). Lista tam zostaje: rozwiń **Używane, gdy sieć była otwarta**. Pole **Zachowaj** może mieć tylko serwer poczty Debiana na tym serwerze, jeśli panel ma pewność, że na jego porcie nie może być nikogo innego. Jeśli je zaznaczysz, maile będą wychodzić bez przerwy. Jeśli do chwili zamknięcia sieci mógł się tam pojawić ktoś inny, zakładka o tym mówi i zachowuje Twoje zaznaczenie.

Na tę listę trafia wszystko, co działa w witrynie, także to, co robi ktoś, kto się do niej włamał. Pozycja na liście nie znaczy więc, że witryna tego potrzebuje. Może na niej brakować zadania, które działa raz w miesiącu, zwłaszcza niedługo po ponownym uruchomieniu serwera. Jeśli lista była kiedyś pełna albo jest za długa, żeby ją pokazać, zakładka o tym mówi: wtedy być może ktoś rozgląda się w witrynie.

Jeśli nie masz pewności, z czego witryna korzysta, zamknij jej sieć wtedy, gdy możesz potem wszystko wypróbować: niech wyśle maila, na przykład o zapomnianym haśle, i otwórz podstrony, które potrzebują innej usługi.

### Gdy coś jest odrzucane

Zakładka pokazuje to przez siedem dni albo do ponownego uruchomienia serwera, w części **Ostatnio odrzucone**. Każdy wiersz mówi, z czym witryna próbowała się połączyć, kto jest tam dziś, na ile panel to wie, i kiedy odrzucono to pierwszy raz. Dopóki wszystko w witrynie działa, nic nie musisz robić. W przeciwnym razie:

1. Przeczytaj, kto tam jest. Może to być aplikacja innej witryny, panel, SSH albo kontener, a panel nie zawsze potrafi to ustalić. To, że na porcie nikt nie nasłuchuje, niewiele znaczy: jutro może tam coś być.
2. Jeśli wiesz, że witryna tego potrzebuje, rozwiń **Zezwól na coś jeszcze** na górze zakładki, wpisz port albo adres z tego wiersza do jednego z dwóch formularzy i potwierdź kodem.

Nie ma do tego przycisku, bo ktoś, kto włamał się do witryny, może wprowadzić na listę dowolny wiersz. Przycisk **Zezwól** może mieć obok siebie tylko serwer poczty Debiana na tym serwerze, jeśli panel ma pewność, że na jego porcie nie może być nikogo innego. Serwer, który ma kontenery albo reguły przekazujące połączenia dalej, nie ma takiego przycisku wcale: za portem może tam być coś innego niż to, co na nim nasłuchuje, i zakładka o tym mówi.

Dwie rzeczy są odrzucane, ale nigdy nie trafiają na listę: pingi oraz adresy, pod którymi chmury wydają tajne dane serwera, takie jak `169.254.169.254`.

Mówi o tym też log aplikacji, najczęściej na jeden z tych sposobów, z adresem i portem, na przykład `127.0.0.1:25` dla serwera poczty na tym serwerze:

| Komunikat | Skąd |
|---|---|
| `Connection refused` | PHP, także o bazie danych na innym serwerze, Redis, PostgreSQL, `ssh` oraz `git` przez SSH |
| `Failed to connect to ... port ...: Could not connect to server`, także jako `cURL error 7` | WordPress, Laravel i inne programy, które używają curl, oraz `git` przez HTTPS |
| `Could not connect to SMTP host. Failed to connect to server` | WordPress, o mailach |
| `ECONNREFUSED` | Node.js |
| `Can't connect to server on` | Polecenie `mariadb` |
| `Operation not permitted` | Wszystko przez UDP oraz `ping` |

Komunikat jest taki sam, gdy usługa nie działa albo nasłuchuje na innym porcie. Tego zakładka nie pokazuje. Jeśli więc coś nadal nie działa, choć jego port jest już dozwolony, sprawdź samą usługę.

Dwa formularze:

- **Port tego serwera** jest dla `127.0.0.1`, `localhost` i każdego innego adresu tego serwera. Obejmuje TCP i UDP, przez IPv4 i IPv6. Dostępne jest wtedy wszystko, co czeka na połączenia na tym porcie, do kogokolwiek należy. Z kontenerem witryna łączy się pod `127.0.0.1` i portem, który on publikuje, a nie pod adresem kontenera.
- **Serwer w sieci prywatnej** jest dla innego serwera lub urządzenia. Wpisz jego adres, na przykład `10.0.0.5`, albo sieć, na przykład `10.0.0.0/24`: im węższa, tym lepiej. Wpisz też port, jeśli go znasz, na przykład 5432 dla PostgreSQL. Z portem obejmuje to TCP i UDP, a bez niego wszystko pod tym adresem, także ping. Adresy, pod którymi chmury wydają tajne dane serwera, zostają zamknięte także wewnątrz takiej sieci. Zamknięty zostaje też sam ten serwer, nawet jeśli jeden z jego adresów należy do tej sieci. Otwarte są natomiast kontenery na tym serwerze, które mają w niej adres, także na portach, których nie publikują: Docker korzysta najczęściej z `172.16.0.0/12`.

Aplikacja za inną witryną nie potrzebuje wyjątku, jeśli łączysz się z nią przez domenę jej witryny, na przykład `https://api.example.com`. Obowiązuje wtedy hasło tamtej witryny.

Witryna może mieć 20 wyjątków. Zanim panel na coś zezwoli, prosi o kod, bo pomaga to także komuś, kto włamał się do witryny. **Usuń** zabiera wyjątek bez kodu. Nie można zezwolić na port z tych, które system przydziela każdemu programowi, który o jakiś poprosi, zwykle od 32768 w górę: ustaw w aplikacji niższy.

**Pozwól tej witrynie łączyć się ze wszystkim** znów otwiera sieć, a panel zapomina wtedy wyjątki.

### Co mówi zakładka

- **Zamknięta:** ustawienia na serwerze zamykają sieć, a potrzebne do tego reguły działają.
- **Otwarta:** witryna może łączyć się ze wszystkim.
- **Na razie otwarta:** sieć powinna być zamknięta, ale brakuje reguł, które to robią. Panel sam je przywraca, zwykle w ciągu kilku sekund. Jeśli to nie mija, zajrzyj na [pulpit](server.md#the-dashboard).
- **Nie ma pewności:** sieć powinna być zamknięta albo miała zostać otwarta, ale coś jest nie tak z regułami. [Pulpit](server.md#the-dashboard) mówi, co zrobić.
- **Nie wiadomo:** panel nie mógł tego ustalić. Załaduj stronę ponownie za chwilę.

Serwer może mieć inne ustawienia niż panel co do sieci, aplikacji za odwrotnym proxy albo tego, czy witryna jest włączona, na przykład dlatego, że zmiana czeka na swoją kolej albo się nie udała. Zakładka mówi o tym wtedy na górze i pokazuje jedne i drugie. Obowiązuje to, co ma serwer. Przy wyjątku, który jest tylko w jednym z tych miejsc, jest to napisane, a formularze pokazują to, co ma panel. Każda zmiana na tej zakładce wprowadza na serwer wszystkie ustawienia witryny, więc pytanie przed nią wymienia też, co jeszcze się przez to zmieni. Jeśli ustawienia panelu otworzyłyby coś, co serwer teraz odrzuca, panel przed ich zastosowaniem prosi o kod, także gdy zmieniasz coś innego, na przykład limity PHP. Tak samo robi, gdy nie może w tej chwili ustalić, co ma serwer.

## Gdy witryna nie działa

- **404 Not Found albo 403 Forbidden.** Katalog publiczny jest pusty albo pliki są w innym. Zakładka **Przegląd** mówi, który to katalog.
- **500 albo pusta strona.** Błędy PHP są na zakładce **Logi**, zobacz [Logi](logs.md).
- **502 Bad Gateway.** PHP albo program za odwrotnym proxy nie odpowiada. Strona **Serwer** pokazuje, czy PHP witryny działa.
- **503.** Witryna jest wyłączona albo dostaje zbyt wiele żądań naraz.
- **W jej logu jest „Connection refused” albo „Could not connect to server”.** Jeśli jej sieć jest zamknięta, zobacz [Gdy coś jest odrzucane](#if-something-is-refused). W przeciwnym razie nie działa usługa, której witryna potrzebuje.
- **Przeglądarka ostrzega przed certyfikatem.** Zobacz [Gdy certyfikat się nie pojawia](certificates.md#if-no-certificate-comes).
- **Przesyłany plik jest za duży.** Limit jest na zakładce **PHP**.
- **Po wielu wdrożeniach witryna działa wolniej.** Każde wdrożenie musi kończyć się poleceniem `simple-panel site reload`, zobacz [Wdrożenia](deployment.md#why-the-reload-comes-last).
- **Wcześniej działała.** Wróć do kopii zapasowej, zobacz [Jedna witryna jest zepsuta](recovery.md#one-site-is-broken).
