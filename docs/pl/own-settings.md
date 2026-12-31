# Własne ustawienia

Niektórych ustawień nie ma w panelu. Możesz wprowadzić je na serwerze, we własnych plikach, których panel nigdy nie zmienia.

Pliki samego panelu nie są na to miejscem: zapisuje je od nowa w ciągu sześciu godzin oraz zawsze, gdy zmieniasz coś, czego dotyczą. Twoja zmiana wtedy przepada i nie zostaje żadna jej kopia. Większość z nich zaczyna się od `# Managed by simple-panel`. Cztery wracają później: te dla logowania przez SSH, dla `sudo` i dla źródeł pakietów, gdy ponownie uruchomisz `sudo simple-panel setup`, a harmonogram kopii zapasowych, gdy wybierzesz go na stronie **Kopie zapasowe**.

| Czego dotyczą | Gdzie wpisać własne ustawienia | Kiedy zaczynają działać |
|---|---|---|
| nginx, dla jednej witryny | `/etc/nginx/simple-panel.d/DOMAIN/own.conf` | `sudo simple-panel nginx reload` |
| nginx jako całość | `/etc/nginx/simple-panel.d/all/own.conf` | `sudo simple-panel nginx reload` |
| PHP, dla wszystkich witryn z jedną wersją | `/etc/php/VERSION/fpm/conf.d/99-own.ini` dla stron, a `/etc/php/VERSION/cli/conf.d/99-own.ini` dla zadań crona, programów i SSH | Uruchom ponownie PHP witryn na stronie **Serwer**, a programy na zakładce **Programy** ich witryny |
| MariaDB | `/etc/mysql/mariadb.conf.d/99-own.cnf` | Uruchom ponownie MariaDB na stronie **Serwer** |
| fail2ban | `/etc/fail2ban/jail.local` | Uruchom ponownie fail2ban na stronie **Serwer** |
| Serwer SSH | `/etc/ssh/sshd_config.d/50-own.conf` | `sudo sshd -t && sudo systemctl reload ssh` |
| Jądro systemu | `/etc/sysctl.d/99-own.conf` | `sudo sysctl --system` |
| Usługa taka jak nginx albo MariaDB | Plik tworzy `sudo systemctl edit nginx` | Uruchom ponownie usługę na stronie **Serwer** |
| Zadania crona, które nie należą do żadnej witryny | `/etc/cron.d/own` albo `sudo crontab -e` | Od razu |
| Logi innych programów | `/etc/logrotate.d/own` | Przy następnej rotacji |
| Aktualizacje | `/etc/apt/apt.conf.d/99-own` | Przy następnym uruchomieniu |

Jeśli panel ustawia to samo, dla PHP, SSH i usług obowiązuje jego wartość: limity PHP są na zakładce **PHP** witryny, a SSH bierze pierwszą wartość, jaką znajdzie. Dla MariaDB, fail2ban, jądra systemu i aktualizacji obowiązuje Twoja. Nie zmieniaj więc `bind-address` w MariaDB, dzięki któremu z bazami danych nie można połączyć się z zewnątrz. Ustawienia jądra, które oddzielają witryny od siebie, są włączane z powrotem.

## Dyrektywy dla nginx

Miejsce tych dla jednej witryny jest w `/etc/nginx/simple-panel.d/DOMAIN/*.conf`, z Twoją domeną zamiast `DOMAIN`. Tego katalogu nie ma, dopóki go nie utworzysz:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

Ostatnie polecenie sprawdza wszystko, czego nginx używa na tym serwerze, i wczytuje to na nowo tylko wtedy, gdy jest poprawne. Zwykłe `sudo nginx -t` sprawdza inny plik, którego ten serwer nie używa, i nic nie mówi o Twoim.

**Jeśli nginx odrzuca Twój plik,** witryny działają dalej z tym, co nginx wczytał wcześniej. Ale dopóki plik nie jest poprawny, nie można zmienić niczego w żadnej witrynie, a po ponownym uruchomieniu serwera nginx by nie wystartował. To polecenie i strona każdej witryny mówią, o którą linię chodzi.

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

Kopie zapasowe zawierają pliki obu rodzajów, ale żadne polecenie ich nie przywraca, zobacz [Po odzyskaniu](recovery.md#after-a-recovery).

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

Nie instaluj drugiego serwera WWW, drugiej bazy danych ani drugiego panelu. Redis zainstalowany przez Ciebie działa dalej, ale wtedy żadna witryna nie może mieć [własnego](redis.md).

## Konta dla ludzi

Konto dla człowieka utwórz poleceniem `sudo adduser NAME`. Każde konto ma numer, a numery od 20000 do 29999 są dla witryn, które nie mogą otwierać portów i mają [jeszcze inne ograniczenia](security.md#what-a-site-cannot-do). `adduser` bierze niski numer. `useradd` może wziąć któryś z tych, chyba że nie pozwala mu na to [ustawienie serwera](server.md#the-numbers-of-accounts).

Konto człowieka z takim numerem nie jest dla panelu witryną: może otwierać porty i łączyć się z siecią, żadna witryna nie dostaje jego numeru, a usunięcie witryny nie przerywa niczego, co działa na tym koncie. Przy nowym koncie może to potrwać pięć minut. Strona **Serwer** je wymienia. Inaczej jest w dwóch przypadkach:

- Konto, którego nazwa zaczyna się od `sp_`, oraz proces z takim numerem, ale bez konta w `/etc/passwd`, na przykład w kontenerze, liczą się jako witryna i obowiązują je te same ograniczenia. Tak samo jest z kontami z katalogu takiego jak LDAP, które mają taki numer: nadaj im tam inne. Nowa witryna bierze numer, którego żadne z nich nie ma.
- Konto z numerem witryny liczy się we wszystkim jako ta witryna: obowiązują je te same ograniczenia, jego sesje SSH kończą się razem z sesjami witryny, a panel usuwa i przywraca tę witrynę dopiero wtedy, gdy to się zmieni. Dzieje się tak tylko wtedy, gdy ktoś użył `useradd -o` albo ręcznie usunął użytkownika witryny. Strona **Serwer** wymienia także takie konto.

Kontu możesz nadać inny numer. W tym przykładzie `jan` ma numer 20001 i dostaje 1500. Zaloguj się na inne konto, które może używać `sudo`, i najpierw sprawdź, czy 1500 jest wolne. To polecenie nie może nic wypisać:

```sh
getent passwd 1500; getent group 1500
```

Potem sprawdź, kto ma numer 20001. Pierwszy wiersz wymienia konta, a drugi witrynę, jeśli jakaś go ma:

```sh
getent passwd 20001; getent passwd | grep ':x:20001:'
sudo grep -B 1 '"UID": 20001$' /var/lib/simple-panel/accounts.json
```

- **Jest tylko `jan`:** wykonaj polecenia poniżej.
- **Jest `jan` i witryna, ale nie ma konta, które zaczyna się od `sp_`:** ktoś usunął użytkownika witryny. Też wykonaj polecenia poniżej, a potem zastosuj ponownie ustawienia witryny albo ją usuń.
- **Jest `jan` i konto, które zaczyna się od `sp_`:** oba mają ten sam numer i polecenia poniżej nie zadziałają. Usuń konto poleceniem `sudo userdel --force jan`, nawet jeśli jest zalogowane. Jego pliki zostają i nadal należą do witryny: przejrzyj je, a potem utwórz konto od nowa poleceniem `sudo adduser jan`.

Większość kont ma grupę o tej samej nazwie i tym samym numerze. Przez `useradd --gid` `jan` może też mieć grupę o innej nazwie albo wspólną z innymi. `id jan` pokazuje ją przy `gid=`. Nie musisz nic z tym robić: polecenia poniżej zmieniają numer grupy tylko wtedy, gdy to także 20001, niezależnie od jej nazwy, a wszyscy jej członkowie w niej zostają. Ci, którzy są zalogowani, muszą się potem zalogować ponownie, aby używać plików grupy. Grupy witryny te polecenia nie ruszają.

Pierwszy z tych wierszy kończy wszystko, co działa z tym numerem. Pozostałe zmieniają konto, a potem szukają innych plików, które do niego należą. Pomijają miejsca witryn, a każdy wykonuje się tylko wtedy, gdy udały się poprzednie:

```sh
sudo pkill -KILL -U 20001; sleep 1
places='/var/(www|log/simple-panel|lib/simple-panel|backups/simple-panel)|/etc/(simple-panel|ssh/authorized_keys\.d)|.*/systemd-private-[^/]*'
group=$(getent group 20001 1500 | grep -v '^sp_' | cut -d: -f1)
sudo usermod --uid 1500 jan &&
  sudo find / -ignore_readdir_race -xdev -regextype posix-extended -regex "${places:?}" -prune -o -uid 20001 -execdir chown -h 1500 {} + &&
  if [ -n "$group" ]; then
    sudo groupmod --gid 1500 "$group" &&
      sudo find / -ignore_readdir_race -xdev -regextype posix-extended -regex "${places:?}" -prune -o -gid 20001 -execdir chgrp -h 1500 {} +
  fi
```

Jeśli pojawi się komunikat, że użytkownik jest „currently used by process” (używany przez proces), coś należącego do `jan` znów się uruchomiło, na przykład zadanie crona albo usługa. Najpierw to zatrzymaj, a potem wykonaj wszystkie wiersze jeszcze raz. Zrób tak również wtedy, gdy nie uda się któryś z pozostałych, na przykład dlatego, że jakiś plik właśnie zniknął: to, co już zrobione, zostaje. Jeśli `/home` albo inny katalog jest osobnym dyskiem, wykonaj wszystkie wiersze jeszcze raz, z tym katalogiem zamiast `/` po obu `find`. Jeśli `jan` ma własne pliki w `/var/www`, zmień je samodzielnie.
