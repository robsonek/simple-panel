# simple-panel: projekt

Data: 2026-12-22. Status: zatwierdzony przez właściciela 2026-12-22. Oznaczenie **[propozycja]** mają decyzje zaproponowane przez wykonawcę i zatwierdzone razem z całością.

## Po co

Dotychczasowy panel (CloudPanel) ma zamknięty kod, rzadkie wydania, a jego własne środowisko PHP dostało poprawkę krytycznej luki dopiero po kilku dniach. Chcemy mały panel hostingowy z podstawowymi funkcjami CloudPanel, w którym aktualizacje składników nie zależą od wydań panelu, a kod możemy sami poprawić. simple-panel ma też docelowo zastąpić `berth`.

## Cele

- Czysty Debian 13 staje się serwerem z działającym panelem po jednym poleceniu.
- Codzienne zarządzanie stronami odbywa się w przeglądarce, bez SSH.
- Pakiety pochodzą z repozytoriów źródłowych (Debian, Sury, nginx.org, MariaDB) i aktualizują się bez udziału wydań panelu.
- Przejęcie jednej strony nie daje dostępu do innych stron, panelu ani roota.

## Poza zakresem

Poczta, DNS, terminal w przeglądarce, menedżer plików, phpMyAdmin, konta klientów i resellerów, limity i pakiety hostingowe, inne systemy niż Debian 13, zarządzanie wieloma serwerami z jednego panelu, automatyczny import z CloudPanel. Do bazy i plików wchodzi się przez SSH/SFTP (baza przez tunel SSH).

## Czego nie wolno zrobić

- Dodać do przeglądarki funkcji, która pozwala wykonać dowolny kod jako root.
- Uzależnić poprawek bezpieczeństwa PHP, nginx lub MariaDB od wydania panelu.
- Zepsuć działających stron przy błędzie albo aktualizacji panelu.

## Założenia i ograniczenia

- Do panelu loguje się tylko właściciel i jego zespół, wszyscy jako administratorzy. Jeśli kiedyś mają wejść klienci, potrzebny jest osobny projekt.
- Debian 13 na maszynie wirtualnej lub fizycznej, amd64 i arm64, minimum 2 GB RAM. Kontenery nie są wspierane.
- Panel jest dostępny publicznie, bez VPN.
- `berth` nie jest przebudowywany. Jego kod jest źródłem, z którego kopiujemy, a samo narzędzie dostaje w tym czasie wyłącznie krytyczne poprawki.
- Instalator odmawia pracy na serwerze zarządzanym przez `berth` albo takim, na którym już działa nginx, MariaDB lub inny panel. Istniejące serwery przenosi się na nową maszynę.

## Rozważone podejścia

| Podejście | Zaleta | Wada |
|---|---|---|
| `berth` instaluje panel z lokalnej maszyny | serwer zabezpieczony przed startem panelu | trzeba instalować `berth` dla jednego użycia |
| Jedno repo, dwa programy, wspólny rdzeń | jedna kopia kodu | przebudowa działającego narzędzia, sprawdzanie obu programów po każdej zmianie |
| **Osobny panel z kodem przeniesionym z `berth`, potem archiwizacja `berth`** | `berth` pozostaje nietknięty i jest planem awaryjnym | do czasu decyzji dwie kopie kodu |
| Gotowy panel (HestiaCP, Jabali) | brak budowy | duży kod, liczne luki albo bardzo młody projekt jednej osoby |

Właściciel wybrał trzecie. Dwie kopie są akceptowalne, bo okres przejściowy jest ograniczony, a `berth` obsługuje jeden serwer.

## Instalacja

```
curl -fsSL https://<domena>/install.sh | sudo bash
```

1. `install.sh` jest krótki i w całości zamknięty w funkcji wywoływanej w ostatniej linii, żeby przerwane pobieranie niczego nie wykonało. Sprawdza system, dodaje repozytorium apt panelu z kluczem o odcisku zapisanym w skrypcie i instaluje pakiet `simple-panel`.
2. `simple-panel setup` pyta o domenę panelu, adres e-mail do Let's Encrypt i publiczny klucz SSH administratora. Te same wartości da się podać flagami.
3. Kolejno konfiguruje: repozytoria z przypiętymi kluczami, automatyczne aktualizacje, SSH, firewall, fail2ban, nginx, domyślną wersję PHP, MariaDB, a na końcu panel.
4. SSH: instalator tworzy konto administratora z podanym kluczem i `sudo` bez hasła oraz losuje hasło awaryjne, które działa tylko w konsoli dostawcy i jest pokazywane raz. Logowania hasłem i logowania roota przez SSH jeszcze nie wyłącza, bo z serwera nie da się sprawdzić, czy klucz działa. Robi to dopiero `sudo simple-panel ssh confirm`, uruchomione przez administratora w nowej sesji SSH; polecenie sprawdza, że sesję otwarto kluczem. Do tego czasu panel pokazuje ostrzeżenie. **[propozycja]**
5. Na końcu wypisuje adres panelu, login i hasło do bramki nginx oraz jednorazowy link do założenia pierwszego konta, ważny 30 minut.

Bez domeny panel działa na adresie IP z certyfikatem samopodpisanym, a instalator wypisuje jego odcisk do porównania w przeglądarce. Ponowne uruchomienie `setup` jest bezpieczne i dokańcza przerwaną instalację.

## Dostęp do panelu

Trzy warstwy, w kolejności, w jakiej spotyka je przeglądarka:

1. **Port 8443 z TLS**, limit zapytań na adres IP, opcjonalna lista dozwolonych adresów (domyślnie wyłączona).
2. **Bramka nginx (Basic Auth)**, domyślnie włączona. Hasło losuje instalator, co najmniej 24 znaki. Zapytanie bez niego nie dociera do kodu panelu. Wyjątków nie ma, także dla plików statycznych. Przy losowym haśle wystarcza skrót SHA-512 crypt, którego sprawdzenie przy każdym zapytaniu jest tanie.
3. **Konto w panelu**: hasło (Argon2id) i obowiązkowe TOTP, kody zapasowe, sesja w ciasteczku `Secure`, `HttpOnly`, `SameSite=Strict`, ochrona CSRF, wygasanie po bezczynności. Operacje niszczące wymagają ponownego podania kodu, tak samo operacje, które dają komuś trwały dostęp albo otwierają stronę: klucz SSH, zadanie cron, nowe hasło bazy, hasło strony, własny certyfikat, cel reverse proxy, rodzaj strony i jej katalog publiczny. Kod trzeba podać za każdym razem, bez zapamiętywania.

fail2ban blokuje adresy po błędach obu logowań. Gdy ktoś zgubi dostęp, root na serwerze używa `simple-panel access reset` (bramka) albo `simple-panel user reset <login>` (konto). Kolejne konta zakłada i usuwa też tylko root (`simple-panel user add|delete <login>`), a panel pokazuje ich listę: kto przejmie sesję, nie może dać sobie trwałego konta. Ostatniego konta nie da się usunąć, a usunięte od razu traci sesje.

Panel korzysta z tego samego nginx co strony. Każda zmiana przechodzi `nginx -t` przed przeładowaniem, a przy błędzie wraca poprzednia konfiguracja, więc błędna strona nie odcina panelu.

## Budowa

```
przeglądarka → nginx :8443 (TLS, Basic Auth) → simple-panel serve (użytkownik simple-panel, SQLite)
                                                        │ gniazdo Unix, stała lista operacji
                                                        ▼
                                               simple-panel agent (root)
                                                        │
                                nginx · PHP-FPM · MariaDB · certbot · ufw · restic · apt
```

- **Jeden program w Go**, uruchamiany w dwóch rolach jako osobne usługi systemd.
- **`serve`** nie ma uprawnień roota ani `sudo`. Trzyma konta, sesje, stan stron, kolejkę zadań i dziennik zdarzeń w SQLite.
- **`agent`** przyjmuje połączenia tylko od użytkownika `simple-panel` (sprawdzenie `SO_PEERCRED`). Zna zamkniętą listę operacji z typowanymi parametrami, na przykład „utwórz stronę” albo „zmień wersję PHP”. Nie ma operacji „wykonaj polecenie” ani „zapisz plik pod ścieżką”.
- **Interfejs**: po angielsku. HTML renderowany w Go (`html/template`), interakcje przez htmx, wygląd z gotowego zestawu komponentów CSS (np. Tabler). Obie biblioteki leżą w repo jako gotowe pliki o przypiętej wersji, bez npm i bez etapu budowania frontendu. Mniej zależności do aktualizowania jest tu celem samym w sobie. **[propozycja]**
- **Zmiany jako zadania**: każda operacja trafia do kolejki, wykonuje się pojedynczo i pokazuje postęp. Nieudana cofa swoje zmiany albo oznacza stronę jako wymagającą uwagi z opisem błędu.
- **Źródło prawdy**: baza panelu decyduje o stronach. Rozbieżności z systemem panel pokazuje i pozwala naprawić przyciskiem, ale nie nadpisuje ich sam.

### Zasady bezpieczeństwa agenta

1. Agent sam sprawdza każdy parametr, niezależnie od `serve`. Domeny, loginy, nazwy baz, wersje i porty mają wąskie dozwolone formaty; znaki sterujące są odrzucane wszędzie.
2. Dane z panelu nigdy nie trafiają do powłoki. Polecenia uruchamia się listą argumentów. Kod z `berth`, który składa polecenia powłoki, wolno przenieść tylko tam, gdzie wejściem są stałe.
3. Operacje na plikach strony wykonuje proces z uprawnieniami użytkownika tej strony. Root nie otwiera ścieżek w katalogach stron, a tam, gdzie to nieuniknione, nie podąża za dowiązaniami.
4. Klucze SSH stron leżą w katalogu należącym do roota, poza katalogami stron, a panel zapisuje je po przetworzeniu, bez opcji podanych przez użytkownika. Logi stron leżą w `/var/log/simple-panel/sites/`.
5. To, co daje roota, nie jest dostępne z przeglądarki: dodatkowe repozytoria apt i pakiety oraz własne fragmenty nginx. Własne fragmenty root umieszcza przez SSH w `/etc/nginx/simple-panel.d/<domena>/`; panel je dołącza i nigdy nie zmienia. Powód: dowolna dyrektywa nginx pozwala zapisać plik jako root.
6. Kopie zdalne konfiguruje root poleceniem `simple-panel backup setup`: podaje dane S3 lub SFTP i dostaje klucz odzyskiwania, który trzeba zapisać poza serwerem, bo bez niego kopii nie da się odczytać. Te dane nie przechodzą przez `serve`. **[propozycja]** Hasło bazy panel pokazuje raz i go nie przechowuje.
7. Każda strona ma własny proces główny PHP-FPM, działający jako użytkownik tej strony, w osobnej usłudze systemd. Wspólny proces dzieliłby między strony pamięć OPcache. Dzięki temu użytkownik strony przeładuje swoje PHP bez `sudo`, a każdej stronie można ograniczyć pamięć. Kosztem jest nieco większe zużycie RAM. **[propozycja]**

Ryzyko, które zostaje: kto przejmie proces `serve`, może zlecać dozwolone operacje na wszystkich stronach, w tym usuwać je i dodawać zadania cron działające jako ich użytkownicy. Nie dostaje przez to roota. Kopie zdalne muszą przetrwać taki atak, dlatego z przeglądarki nie da się ich usunąć ani skrócić czasu przechowywania. Czas ten ustawia root na serwerze i liczy się on w dniach, nie w sztukach, żeby seria nowych kopii nie wypchnęła dobrych. Przed przejęciem roota chroni dopiero blokada obiektów lub wersjonowanie po stronie S3, co opisuje dokumentacja.

## Funkcje: etap 1

- **Strony**: PHP (ustawienia: ogólne, WordPress, Laravel), statyczna, reverse proxy. Dodanie, wyłączenie i usunięcie, aliasy, przekierowania, katalog publiczny (np. `public` lub `current/public`), HTTP/3, ruch tylko z Cloudflare, hasło na stronę, blokada adresów IP. Każda strona ma własnego użytkownika systemowego i katalog `/var/www/<domena>`. Procesy strony (PHP, zadania cron, sesje SSH) nie mogą wybrać portu, na którym nasłuchują (port 0, dla którego numer dobiera jądro, jest dozwolony, ale bez opcji `IP_LOCAL_PORT_RANGE`, którą proces mógłby narzucić jądru numer; porty SSH, panelu, MariaDB i te otwarte na stronie zapory agent dodatkowo rezerwuje, jeśli leżą w zakresie jądra), więc aplikacja, do której kieruje reverse proxy, działa jako osobna usługa, a nie jako proces strony. Numery użytkowników od 20000 do 29999 są zarezerwowane dla stron: jądro nie pozwala im otwierać portów, więc inny użytkownik serwera nie powinien mieć takiego numeru.
- **PHP**: wiele wersji naraz, wybór dla każdej strony, osobny proces PHP-FPM. Instalacja wersji z listy; niewspierane oznaczone ostrzeżeniem. Zmiana wybranych ustawień: `memory_limit`, limit wysyłki, `max_execution_time`, `max_input_vars`, liczba procesów.
- **Certyfikaty**: Let's Encrypt przez HTTP-01 z odnawianiem, własny certyfikat, samopodpisany do czasu ustawienia DNS.
- **Bazy**: MariaDB z mariadb.org, bazy i użytkownicy przypisani do strony, zmiana hasła. Dostęp tylko lokalny.
- **Cron**: zadania działające jako użytkownik strony, podgląd ostatniego wyniku.
- **SSH/SFTP**: klucze publiczne na stronę, bez haseł.
- **Logi**: nginx, PHP i cron dla strony, z filtrem.
- **Firewall**: reguły port, protokół, źródło. Portu SSH i panelu nie da się zamknąć z przeglądarki.
- **Kopie zapasowe**: restic, lokalnie oraz S3 lub SFTP. Pliki i baza każdej strony, a także baza i konfiguracja panelu. Kopia na żądanie, harmonogram, przywrócenie jednej strony (pliki, baza albo oba). Usunięcie strony wykonuje najpierw ostatnią kopię, która wygasa zgodnie z ustawionym czasem przechowywania.
- **Serwer**: obciążenie, dysk, stan usług i ich restart, oczekujące aktualizacje z przyciskiem „zainstaluj teraz”, informacja o potrzebnym restarcie, dziennik zdarzeń.

## Funkcje: etap 2, warunek archiwizacji `berth`

Lista wynika z konfiguracji jedynego serwera produkcyjnego na `berth`:

- wdrażanie przez Deployer: układ `releases/current/shared`, klucz do repozytorium, przeładowanie własnego PHP-FPM przez użytkownika strony;
- Horizon lub zwykłe procesy kolejki, harmonogram Laravela, dodatkowe procesy działające stale, jako usługi z podglądem stanu i restartem;
- dwie instancje Valkey na stronę (cache i sesje oraz kolejka) z limitem pamięci, dostępne tylko dla użytkownika strony;
- strojenie MariaDB (m.in. buffer pool, rozmiar logu, liczba połączeń, slow log);
- strefa czasowa, nazwa hosta, swap, sysctl;
- dodatkowe repozytoria apt z przypiętym kluczem i pakiety, poleceniem roota na serwerze.

## Aktualizacje

- `unattended-upgrades` obejmuje poprawki bezpieczeństwa Debiana oraz Sury, nginx.org, MariaDB i repozytorium panelu. Zasady wykluczania metapakietów są przeniesione z `berth`. Dla Sury, nginx.org, MariaDB i repozytorium panelu można włączyć tryb ręczny: aktualizacje z tego źródła czekają wtedy na kliknięcie, a panel stale o tym ostrzega. Poprawek bezpieczeństwa Debiana nie da się wyłączyć z panelu. Własne pliki apt właściciela mają pierwszeństwo, a panel pokazuje, co z nich wynika.
- Panel sprawdza dostępność aktualizacji co 6 godzin i pokazuje je z przyciskiem natychmiastowej instalacji dla każdego źródła. Instalacja działa jako osobna usługa, więc przeżywa restart panelu, zachowuje zmienione pliki konfiguracji i niczego nie usuwa. Raz dziennie agent odnawia przypięte klucze repozytoriów.
- Nowy serwer i nowa strona dostają PHP 8.5 (do wersji 0.1.0 było to 8.4). Serwer postawiony wcześniej zachowuje swoją wersję i nic nie instaluje na nim innej samo z siebie.
- Jeśli Sury przestanie działać, strony na PHP 8.4 można przełączyć na pakiety z Debiana, który innej wersji nie ma. Strona na 8.5 musi najpierw wrócić do 8.4. W pierwszym etapie to opisana procedura, nie przycisk.
- Pakiety panelu podpisuje klucz trzymany poza serwerem z repozytorium i poza CI. Aktualizacja panelu nie przerywa działania stron.
- Po aktualizacji panelu agent zapisuje od nowa pliki pochodzące z szablonów: najpierw wspólne, potem strona po stronie, każdą część z testem i wycofaniem. Suma kontrolna zapisana przed każdym zapisem mówi, czy ktoś zmienił plik ręcznie; taki plik zostaje, panel go pokazuje i po podaniu kodu zapisuje od nowa.
- CI sprawdza podatności zależności Go i bibliotek frontendu codziennie. Poprawka bezpieczeństwa Go lub biblioteki oznacza nowe wydanie panelu.
- Biblioteki frontendu są spisane w jednym pliku: nazwa, wersja, adres źródłowy i suma kontrolna. Jedno polecenie pobiera wskazaną wersję, podmienia plik i zapisuje nową sumę. CI porównuje pliki z sumami, a gdy pojawi się nowsza wersja, otwiera propozycję zmiany. Scala ją człowiek po przejściu testów interfejsu.

## Kod z `berth` i `aiPanel`

Bierzemy szablony, reguły i przypadki testowe dla: repozytoriów i kluczy, aktualizacji, firewalla, SSH, nginx, PHP, MariaDB, certyfikatów i kopii. Kod `berth` składa polecenia powłoki, więc bez większych zmian przejdzie głównie przygotowanie serwera, gdzie wejściem są stałe. Obsługę stron piszemy od nowa zgodnie z zasadami agenta, podobnie jak kopię całej strony i jej przywracanie, bo `berth` kopiuje tylko `shared/` i bazę, a przywraca się ręcznie. Każda strona ma własną wersję PHP, więc założenie jednej wersji na serwer znika. Pomijamy: SSH, kreator, konfigurację YAML. Z `aiPanel` bierzemy tylko model zagrożeń jako listę kontrolną.

## Testy i kryteria odbioru

Testy jednostkowe działają lokalnie, a pełny przebieg na prawdziwym, czystym Debianie 13. Etap 1 jest gotowy, gdy:

1. instalacja jednym poleceniem kończy się działającym panelem, a jej powtórzenie niczego nie psuje;
2. strony na dwóch różnych wersjach PHP działają obok siebie, a jedna nie odczyta plików, bazy ani gniazda drugiej i nie dzieli z nią procesu głównego PHP-FPM;
3. bez hasła bramki żadne zapytanie nie dociera do `serve`;
4. testy ataków na agenta (dowiązania, `..`, nowe linie, wstrzyknięcie argumentów, obcy proces na gnieździe) kończą się odmową;
5. błędna konfiguracja jednej strony nie zatrzymuje pozostałych ani panelu;
6. stronę da się odtworzyć z kopii zdalnej na nowym serwerze, mając tylko dane dostępowe i klucz odzyskiwania;
7. zatrzymanie panelu i agenta nie wpływa na działanie stron;
8. przegląd bezpieczeństwa nie zostawia otwartych błędów krytycznych ani wysokich.

## Kolejność i decyzja o `berth`

1. Etap 1, potem pilotaż na jednym mniej ważnym serwerze.
2. Etap 2 i próbne przeniesienie kopii serwera produkcyjnego na nową maszynę.
3. Właściciel ocenia wynik. Jeśli jest dobry, serwer produkcyjny przechodzi na simple-panel, a `berth` zostaje zarchiwizowany z informacją, że zastępuje go simple-panel. Jeśli nie, simple-panel jest porzucany, a serwer na `berth` działa dalej bez zmian.

## Zostawione wykonawcy

Biblioteki Go, format wiadomości na gnieździe, schemat SQLite, wygląd ekranów, dokładne limity i progi, podział na pakiety, sposób uruchamiania zadań cron, narzędzie do budowy pakietu deb.

## Do ustalenia przed pierwszym wydaniem

Domena, z której pobierany jest instalator i pakiety. Nie blokuje budowy.
