# Własne ustawienia

Niektórych ustawień nie ma w panelu. Możesz wprowadzić je na serwerze, we własnych plikach, których panel nigdy nie zmienia.

Pliki samego panelu się do tego nie nadają: panel zapisuje je od nowa w ciągu sześciu godzin oraz zawsze, gdy zmieniasz coś, czego dotyczą. Twoja zmiana wtedy przepada i nie zostaje żadna jej kopia. Większość z nich zaczyna się od `# Managed by simple-panel`. Cztery wracają później: te dla logowania przez SSH, dla `sudo` i dla źródeł pakietów, gdy ponownie uruchomisz `sudo simple-panel setup`, a harmonogram kopii zapasowych, gdy wybierzesz go na stronie **Kopie zapasowe**.

| Czego dotyczą | Gdzie wpisać własne ustawienia | Kiedy zaczynają działać |
|---|---|---|
| nginx, dla jednej witryny | `/etc/nginx/simple-panel.d/DOMAIN/own.conf` | `sudo simple-panel nginx reload` |
| nginx jako całość | `/etc/nginx/simple-panel.d/all/own.conf` | `sudo simple-panel nginx reload` |
| PHP, dla wszystkich witryn z jedną wersją | `/etc/php/VERSION/fpm/conf.d/99-own.ini` dla stron WWW, a `/etc/php/VERSION/cli/conf.d/99-own.ini` dla zadań crona, programów i SSH | Uruchom ponownie PHP witryn na stronie **Serwer**, a programy na zakładce **Programy** ich witryny |
| MariaDB | `/etc/mysql/mariadb.conf.d/99-own.cnf` | Uruchom ponownie MariaDB na stronie **Serwer** |
| PostgreSQL, wspólnie dla wszystkich witryn | `/etc/simple-panel/postgresql/own.conf` | Uruchom ponownie PostgreSQL witryn na stronie **Serwer** |
| fail2ban | `/etc/fail2ban/jail.local` | Uruchom ponownie fail2ban na stronie **Serwer** |
| Serwer SSH | `/etc/ssh/sshd_config.d/50-own.conf` | `sudo sshd -t && sudo systemctl reload ssh` |
| Jądro systemu | `/etc/sysctl.d/99-own.conf` | `sudo sysctl --system` |
| Usługa taka jak nginx albo MariaDB | Plik tworzy `sudo systemctl edit nginx` | Uruchom ponownie usługę na stronie **Serwer** |
| Zadania crona, które nie należą do żadnej witryny | `/etc/cron.d/own` albo `sudo crontab -e` | Od razu |
| Logi innych programów | `/etc/logrotate.d/own` | Przy następnej rotacji |
| Aktualizacje | `/etc/apt/apt.conf.d/99-own` | Przy następnym uruchomieniu |

Jeśli panel ustawia to samo, dla PHP, SSH i usług obowiązuje jego wartość: limity PHP są na zakładce **PHP** witryny, a SSH bierze pierwszą wartość, jaką znajdzie. Dla MariaDB, PostgreSQL, fail2ban, jądra systemu i aktualizacji obowiązuje Twoja. Nie zmieniaj więc `bind-address` w MariaDB ani `listen_addresses` i `port` w PostgreSQL: panel dba o nie sam. Dzięki nim z bazami danych nie można połączyć się z zewnątrz, a gdy któraś ma [bezpośredni dostęp](databases.md#direct-access), dba o to zapora. Ustawienia jądra, które oddzielają witryny od siebie, są włączane z powrotem.

## Dyrektywy dla nginx

Dyrektywy dla jednej witryny wpisz do plików `/etc/nginx/simple-panel.d/DOMAIN/*.conf`, z Twoją domeną zamiast `DOMAIN`. Tego katalogu nie ma, dopóki go nie utworzysz:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

Ostatnie polecenie sprawdza wszystko, czego nginx używa na tym serwerze, i wczytuje to na nowo tylko wtedy, gdy jest poprawne. Zwykłe `sudo nginx -t` sprawdza inny plik, którego ten serwer nie używa, i nic nie mówi o Twoim.

**Jeśli nginx odrzuca Twój plik,** witryny działają dalej z tym, co nginx wczytał wcześniej. Ale dopóki plik nie jest poprawny, nie można zmienić niczego w żadnej witrynie, a po ponownym uruchomieniu serwera nginx by nie wystartował. Polecenie z przykładu i strona każdej witryny podają, w którym wierszu jest błąd.

Ten przykład działa dla każdego rodzaju witryny. Sprawia, że inne witryny nie mogą pokazywać Twojej na swoich stronach:

```nginx
add_header Content-Security-Policy "frame-ancestors 'self'" always;
```

A ten przekierowuje cały katalog:

```nginx
location ^~ /old-shop/ {
    return 301 https://shop.example.com$request_uri;
}
```

Uważaj z `location`. To, co tam napiszesz, zastępuje to, co panel ma dla tych ścieżek: bez Twojego własnego `proxy_pass` odwrotne proxy nie przekazuje ich dalej, a witryna PHP nie wysyła ich do `index.php`. Test tego nie wykrywa, więc obejrzyj potem witrynę.

Te pliki są wewnątrz bloku `server` witryny. Witryna, która jest wyłączona, ich nie używa.

### Dla nginx jako całości

Pliki `/etc/nginx/simple-panel.d/all/*.conf` dotyczą wszystkich witryn. Są wewnątrz bloku `http`, więc to jest miejsce na `map`, `log_format`, `limit_req_zone` albo własny blok `server`:

```nginx
map $http_user_agent $bad_bot {
    default      0;
    ~*ExampleBot 1;
}
```

Plik dla jednej witryny może tego potem użyć:

```nginx
if ($bad_bot) {
    return 403;
}
```

Dyrektywa, którą panel już tam ma, na przykład `gzip` albo `ssl_protocols`, nie może tam wystąpić dwa razy: nginx mówi wtedy, że to duplikat. Wpisz ją do pliku każdej witryny, która potrzebuje innej wartości.

Witryna z włączoną opcją [Tylko https](certificates.md#only-https) wysyła nagłówki z `add_header` z plików obu rodzajów. Nie ustawiaj tego samego w obu, bo przyjdzie dwa razy.

Kopie zapasowe zawierają pliki obu rodzajów, ale żadne polecenie ich nie przywraca, zobacz [Po odzyskaniu](recovery.md#after-a-recovery).

## Ustawienia PostgreSQL

Każda witryna, która ma w nim bazę, ma [własny PostgreSQL](databases.md#mariadb-or-postgresql), ale plik jest jeden dla wszystkich. To, co w nim wpiszesz, obowiązuje w każdym z osobna. Gdy jakaś witryna ma już taką bazę, to na przykład daje każdemu PostgreSQL do 256 MB pamięci na jego dane:

```sh
echo 'shared_buffers = 256MB' | sudo tee /etc/simple-panel/postgresql/own.conf
```

Potem uruchom ponownie PostgreSQL witryn na stronie **Serwer**, w części **Usługi**. Plik jest przy tym najpierw sprawdzany. Jeśli jest w nim błąd, PostgreSQL działa dalej z tym, co wczytał wcześniej. Popraw go szybko, bo po ponownym uruchomieniu serwera PostgreSQL już by nie wystartował.

Aby ustawić coś tylko dla jednej bazy danych, zaloguj się do witryny, połącz się jako użytkownik tej bazy i użyj `ALTER DATABASE`:

```sh
psql -h 127.0.0.1 -U USER -c "ALTER DATABASE NAME SET work_mem = '32MB'" NAME
```

Obowiązuje to od następnego połączenia i jest w kopiach zapasowych.

## Jak długo błędne hasła blokują adres

Po pięciu błędnych hasłach w ciągu dziesięciu minut adres przez godzinę nie może połączyć się z SSH. Zmienia to ten plik:

```sh
sudo nano /etc/fail2ban/jail.local
```

Na przykład, aby na dobę blokować każdego, kto zgaduje hasła SSH:

```ini
[sshd]
bantime = 1d
```

Potem uruchom ponownie fail2ban na stronie **Serwer** w części **Usługi**.

## Reguły nftables

Jeśli oprócz zapory panelu używasz reguł `nftables`, umieść je we własnej tabeli. Wczytuj ją własną usługą: instalator wyłącza `nftables.service` i `firewalld.service`, które przy starcie lub zatrzymaniu usuwają reguły wszystkich innych. Tabela `simple_panel` należy do panelu, który zapisuje ją od nowa, gdy tylko zostanie zmieniona albo zniknie. `flush ruleset` usuwa też reguły zapory i fail2ban, a te same nie wracają: wykonaj potem `sudo ufw reload && sudo systemctl restart fail2ban`. Przez chwilę, a jeśli agent nie działa, to dopóki znów nie zacznie działać, witryny [mogą łączyć się ze wszystkim](sites.md#what-a-site-reaches).

W dwóch przypadkach Twoja własna konfiguracja może odciąć witrynę od czegoś więcej, niż robi to panel:

- **Program, który ustawia znacznik połączeń,** na przykład klient VPN albo routing według Twoich własnych reguł, może odciąć witrynę od jej własnych programów pomocniczych, takich jak przeglądarka, która tworzy dla niej pliki PDF.
- **Tunel IPsec, którego drugi koniec ma adres prywatny:** witryna nie może połączyć się z tym, co jest dostępne przez ten tunel.

## Własne programy

Możesz instalować inne pakiety przez `apt` i uruchamiać własne usługi. Daj każdej usłudze własnego użytkownika systemowego, poleceniem `sudo useradd --system NAME` z jego nazwą zamiast `NAME`, i niech nasłuchuje na `127.0.0.1`, jeśli odwiedzający łączą się z nią przez [odwrotne proxy](sites.md#a-reverse-proxy). Jak utworzyć konto dla człowieka, mówi część [Konta dla ludzi](#accounts-for-people).

Nowa witryna nie może połączyć się z taką usługą bezpośrednio. Jeśli jej aplikacja tego potrzebuje, na przykład wyszukiwarki albo serwera poczty, [zezwól na port tej usługi](sites.md#an-application-that-needs-more) dla tej jednej witryny.

Nie instaluj drugiego serwera WWW ani drugiego panelu. Własna MariaDB, MySQL albo PostgreSQL powinny być w kontenerze, zobacz [Własny PostgreSQL albo MariaDB](databases.md#a-postgresql-or-mariadb-of-your-own-on-this-server). Redis zainstalowany przez Ciebie działa dalej, ale wtedy żadna witryna nie może mieć [własnego](redis.md).

## Konta dla ludzi

Konto dla człowieka utwórz poleceniem `sudo adduser NAME`.

Każde konto ma numer, a numery od 20000 do 29999 należą do witryn. Kto ma jeden z nich, jest traktowany jak witryna: nie może otwierać portów i ma [jeszcze inne ograniczenia](security.md#what-a-site-cannot-do). `adduser` bierze najniższy wolny numer od 1000, a instalator pilnuje, żeby `useradd` też nie sięgał po numery witryn, przez `UID_MAX` i `GID_MAX` w `/etc/login.defs`. Po prostu nie wybieraj samodzielnie żadnego z tych numerów. Jeśli przy przejściu na następną wersję Debian zapyta, co zrobić z tym plikiem, zachowaj swój albo wykonaj potem jeszcze raz `sudo simple-panel setup`.
