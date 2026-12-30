# Zapora

Zapora wpuszcza tylko to, czego potrzebuje serwer. Dla witryn nie musisz niczego zmieniać.

**Stan** na stronie **Zapora** mówi, czy jest włączona. Jeśli jest tam napisane, że wpuszcza tylko to, co jest poniżej, żadna reguła dla tego serwera nie otwiera niczego więcej. W przeciwnym razie wymienia to, co trzeba sprawdzić.

## Porty, które są otwarte

| Port | Do czego |
|---|---|
| 22/tcp albo ten, który został ustawiony dla SSH | SSH i SFTP |
| 80/tcp i 443/tcp | witryny, a na 443 także panel |
| 443/udp | witryny przez HTTP/3 |

Są w części **Porty serwera** i panel nie może ich zamknąć. Jeśli któryś z nich nie jest **Otwarty**, wiersz pod nim mówi dlaczego i co z tym zrobić.

## Otwieranie portu

Potrzebujesz tego tylko dla własnego programu, z którym inni mają łączyć się bezpośrednio. Program za [odwrotnym proxy](sites.md#a-reverse-proxy) nie potrzebuje portu, podobnie jak baza danych, z którą [łączysz się przez SSH](databases.md#using-a-database-program-on-your-computer).

1. Wybierz **Otwórz port** na stronie **Zapora** i wpisz port oraz protokół. Większość programów używa TCP.
2. Jeśli nie każdy ma móc się łączyć, wpisz w polu **Tylko dla (opcjonalnie)** adres albo zakres adresów, na przykład `192.0.2.7`. Jeśli to pole jest puste, połączyć może się każdy w internecie.
3. W polu **Notatka (opcjonalnie)** wpisz, do czego jest ten port.
4. Wybierz **Dalej** i potwierdź to kodem.

Lista mówi potem przy każdym porcie, kto ma dostęp i co tam nasłuchuje. Zielone **Otwarty** oznacza, że jest tak, jak ma być. Pomarańczowy kolor oznacza, że coś jest inaczej, na przykład na serwerze brakuje tej reguły. Czerwony oznacza, że dostęp ma każdy, bo zapora jest wyłączona albo wpuszcza wszystko, czego nie dotyczy żadna reguła.

Obcy znajdują otwarte porty w ciągu kilku minut. Jeśli połączyć może się każdy, program, który tam działa, musi sam dbać o to, aby nie wpuszczać obcych.

**Usuń** obok portu znów go zamyka. Wcześniej panel mówi, co tam nasłuchuje i kto nadal ma dostęp z powodu innej reguły z Twojej listy. Kto jest już połączony, może działać dalej do końca tego połączenia.

Aby otworzyć port tylko dla swojego VPN, wpisz w polu **Tylko dla (opcjonalnie)** sieć tego VPN, na przykład `10.8.0.0/24`. Port samego VPN też jest jednym z Twoich portów. Jeśli to Twoja jedyna droga do serwera, nie zamykaj go: odetnie Ci to dostęp.

## Gdy z portem nie można się połączyć

- **Nic na nim nie nasłuchuje.** Strona **Zapora** mówi to przy tym porcie. Najpierw uruchom program. Musi nasłuchiwać na adresie serwera, a nie tylko na `127.0.0.1`.
- **Twój dostawca też ma zaporę.** Otwórz port także w niej.
- **Zamyka go czyjaś reguła.** Jest w części **Inne reguły**, a usuwa ją **Usuń te reguły**.
- **Twój adres jest zablokowany.** Po błędnych hasłach do SSH z Twojego adresu przez godzinę nie można połączyć się przez SSH. Zobacz [Utracony dostęp](access.md#lost-access).

Jeśli strona mówi, że serwer nie ma wszystkich Twoich portów, że zmiana jest wykonana tylko w połowie albo że ostatnia się nie udała, wybierz **Zastosuj ponownie reguły**.

## Reguły dodane przez `ufw`

Panel korzysta z `ufw`, a jego reguły należą do panelu. Swoje dodawaj na stronie **Zapora**, a nie poleceniem `ufw`:

- **Dodajesz regułę przez `ufw`.** Działa od razu, ale jest w części **Inne reguły**. Znika przy następnej zmianie na tej stronie, a pytanie przed zmianą ją wymienia. Jeśli potrzebujesz tego, co otwiera, najpierw otwórz ten port w panelu.
- **Usuwasz regułę panelu przez `ufw`.** Wraca w ciągu sześciu godzin. Użyj **Usuń** na tej stronie.
- **Uruchamiasz ponownie `sudo simple-panel setup`.** Polecenie usuwa wszystko, co nie pochodzi z panelu, i wymienia każdą regułę.

**Usuń te reguły** od razu usuwa wszystko z części **Inne reguły**. Jeśli któraś z nich kogoś nie wpuszcza, panel prosi o kod, bo potem ta osoba ma dostęp.

Panel tylko otwiera porty. Nie ma reguł, które blokują pojedyncze adresy. Po błędnych hasłach do SSH serwer robi to sam.

Tych rzeczy panel nie rusza i nie pokazuje:

- reguł dla ruchu, który serwer tylko przekazuje dalej (`ufw route`), i dla połączeń, które sam nawiązuje (`ufw allow out`),
- tego, co ktoś wpisał ręcznie do innych plików `ufw`, takich jak `/etc/ufw/before.rules`, albo do nftables,
- portów kontenerów i maszyn wirtualnych, na przykład z Dockera, Podmana albo libvirt, które zwykle omijają te reguły.

Jeśli otwarty jest port Dockera, który panel zauważy, **Stan** go wymienia. Aby nie wpuszczać innych, opublikuj port tylko dla tego serwera, na przykład `127.0.0.1:8080:80` zamiast `8080:80`, i użyj [odwrotnego proxy](sites.md#a-reverse-proxy).

Nie używaj obok `ufw` drugiej zapory, takiej jak firewalld albo plik nftables: takie zapory usuwają sobie nawzajem reguły. Panel ma w nftables własną tabelę, `simple_panel`. Dotyczy ona tego, z czym mogą łączyć się witryny na tym serwerze, a nie tego, kto ma dostęp do serwera. Odmawia czegoś tylko [witrynom](sites.md#what-a-site-reaches). Dla innych programów niczego nie zmienia i nie zależy od niej żadna inna reguła. Jeśli coś ją usunie, panel ją przywróci.

## Gdy zapora jest wyłączona

To polecenie włącza ją z regułami panelu:

```sh
sudo simple-panel setup
```

Aby ją wyłączyć, uruchom `sudo ufw disable`. Wtedy z każdym portem serwera można się połączyć. Zapora zatrzymana tylko przez `systemctl` wraca w ciągu sześciu godzin.
