# Własne ustawienia

Niektórych ustawień nie ma w panelu. Możesz wprowadzić je na serwerze, w plikach, których panel nie rusza.

## Dyrektywy dla nginx

Ich miejsce jest w `/etc/nginx/simple-panel.d/DOMAIN/*.conf`, z Twoją domeną zamiast `DOMAIN`. Panel dołącza te pliki do witryny i nigdy ich nie zmienia. Tego katalogu nie ma, dopóki go nie utworzysz:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

Ostatnie polecenie sprawdza wszystko, czego nginx używa na tym serwerze, i wczytuje to na nowo tylko wtedy, gdy jest poprawne. Zwykłe `sudo nginx -t` sprawdza inny plik, którego ten serwer nie używa, i nic nie mówi o Twoim.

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

Te pliki są wewnątrz bloku `server` witryny, więc własny blok `server` nie jest tam możliwy. Witryna, która jest wyłączona, ich nie używa.

Kopie zapasowe zawierają te pliki, ale żadne polecenie ich nie przywraca, zobacz [Po odzyskaniu](recovery.md#after-a-recovery).

## Pliki, które zapisuje panel

Nie zmieniaj ich, na przykład tych w `/etc/simple-panel/nginx`. Aktualizacja panelu zostawia taką zmianę, a panel Ci ją pokazuje. Ale zawsze, gdy zmieniasz w panelu ustawienia witryny albo jej Redisa, zadania crona lub programy, jej pliki są zapisywane od nowa i Twoja zmiana wtedy przepada. Przy ustawieniach panel najpierw wymienia te pliki i prosi o kod, chyba że witryna jest wyłączona. Większość z nich zaczyna się od `# Managed by simple-panel`.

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

Jeśli oprócz zapory panelu używasz reguł `nftables`, umieść je we własnej tabeli. Tabela `simple_panel` należy do panelu, który zapisuje ją od nowa, gdy tylko zostanie zmieniona albo zniknie. `flush ruleset` usuwa też reguły zapory i fail2ban, a te same nie wracają: wykonaj potem `sudo ufw reload && sudo systemctl restart fail2ban`. Otwiera też na chwilę witryny, których [sieć jest zamknięta](sites.md#what-a-site-reaches), a jeśli agent nie działa, to dopóki znów nie zacznie działać.

W dwóch przypadkach Twoja własna konfiguracja może odciąć witrynę z zamkniętą siecią od czegoś więcej, niż robi to panel:

- **Program, który ustawia znacznik połączeń,** na przykład klient VPN albo routing według Twoich własnych reguł, może odciąć witrynę od jej własnych programów pomocniczych, takich jak przeglądarka, która tworzy dla niej pliki PDF.
- **Tunel IPsec, którego drugi koniec ma adres prywatny:** witryna nie może połączyć się z tym, co jest dostępne przez ten tunel.

## Własne programy

Możesz instalować inne pakiety przez `apt` i uruchamiać własne usługi. Daj każdej usłudze własnego użytkownika systemowego, poleceniem `sudo useradd --system NAME` z jego nazwą zamiast `NAME`, i niech nasłuchuje na `127.0.0.1`, jeśli odwiedzający łączą się z nią przez [odwrotne proxy](sites.md#a-reverse-proxy). Jak utworzyć konto dla człowieka, mówi część [Konta dla ludzi](#accounts-for-people).

Nowa witryna nie może połączyć się z taką usługą bezpośrednio. Jeśli jej aplikacja tego potrzebuje, na przykład wyszukiwarki albo serwera poczty, [zezwól na port tej usługi](sites.md#an-application-that-needs-more) dla tej jednej witryny.

Nie instaluj drugiego serwera WWW, drugiej bazy danych ani drugiego panelu. Redis zainstalowany przez Ciebie działa dalej, ale wtedy żadna witryna nie może mieć [własnego](redis.md).

## Konta dla ludzi

Konto dla człowieka utwórz poleceniem `sudo adduser NAME`.

Każde konto ma numer, a numery od 20000 do 29999 należą do witryn. Kto ma jeden z nich, liczy się jako witryna: nie może otwierać portów i ma [jeszcze inne ograniczenia](security.md#what-a-site-cannot-do). `adduser` bierze najniższy wolny numer od 1000, a instalator sprawia, że `useradd` też daje niższe, przez `UID_MAX` i `GID_MAX` w `/etc/login.defs`. Po prostu nie wybieraj samodzielnie żadnego z tych numerów. Jeśli przy przejściu na następną wersję Debian zapyta, co zrobić z tym plikiem, zachowaj swój albo wykonaj potem jeszcze raz `sudo simple-panel setup`.
