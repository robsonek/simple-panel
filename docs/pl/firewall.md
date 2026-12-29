# Zapora

Zapora wpuszcza tylko to, czego potrzebuje serwer. Dla witryn nie musisz niczego zmieniać.

**Stan** na stronie **Zapora** mówi, czy jest włączona. Jeśli jest tam napisane, że wpuszcza tylko to, co jest poniżej, żadna reguła `ufw` dla tego serwera nie otwiera niczego więcej. W przeciwnym razie wymienia to, co trzeba sprawdzić.

## Porty, które są otwarte

| Port | Do czego |
|---|---|
| 22/tcp albo ten, który został ustawiony dla SSH | SSH i SFTP |
| 80/tcp i 443/tcp | witryny |
| 443/udp | witryny przez HTTP/3 |
| 8443/tcp | panel |

Są w części **Porty serwera** i panel nie może ich zamknąć. Jeśli któryś z nich nie jest **Otwarty**, wiersz pod nim mówi dlaczego i co z tym zrobić.

## Otwieranie portu

Potrzebujesz tego tylko dla własnego programu, z którym inni mają łączyć się bezpośrednio. Program za [odwrotnym proxy](sites.md#a-reverse-proxy) nie potrzebuje portu, podobnie jak baza danych, z którą [łączysz się przez SSH](databases.md#using-a-database-program-on-your-computer).

1. Wybierz **Otwórz port** na stronie **Zapora** i wpisz port oraz protokół. Większość programów używa TCP.
2. Jeśli nie każdy ma móc się łączyć, wpisz w polu **Tylko dla (opcjonalnie)** adres albo zakres adresów, na przykład `192.0.2.7`. Jeśli to pole jest puste, połączyć może się każdy w internecie.
3. W polu **Notatka (opcjonalnie)** wpisz, do czego jest ten port.
4. Wybierz **Dalej** i potwierdź to kodem.

Lista mówi potem przy każdym porcie, kto ma dostęp i co tam nasłuchuje. Zielone **Otwarty** oznacza, że jest tak, jak ma być. Pomarańczowy kolor oznacza, że coś jest inaczej, na przykład inna reguła `ufw` zamyka port albo wpuszcza też innych. Czerwony oznacza, że dostęp ma więcej osób, niż wynika z Twojej reguły, bo zapora wpuszcza wszystko, czego nie dotyczy żadna reguła.

Obcy znajdują otwarte porty w ciągu kilku minut. Jeśli połączyć może się każdy, program, który tam działa, musi sam dbać o to, aby nie wpuszczać obcych.

**Usuń** obok portu znów go zamyka. Wcześniej panel mówi, co tam nasłuchuje i kto nadal ma dostęp z powodu innej reguły. O kod pyta tylko wtedy, gdy ta sama zmiana otwiera coś innego albo znosi ograniczenie, zobacz [niżej](#a-code-when-something-opens). Kto jest już połączony, może działać dalej do końca tego połączenia.

Jeśli masz dostęp do serwera tylko przez port otwarty przez Ciebie, na przykład port VPN, nie zamykaj go: odetnie Ci to dostęp.

## Gdy z portem nie można się połączyć

- **Nic na nim nie nasłuchuje.** Strona **Zapora** mówi to przy tym porcie. Najpierw uruchom program. Musi nasłuchiwać na adresie serwera, a nie tylko na `127.0.0.1`.
- **Twój dostawca też ma zaporę.** Otwórz port także w niej.
- **Zamyka go inna reguła.** Strona ją wymienia.
- **Twój adres jest zablokowany.** Po błędnych hasłach z Twojego adresu przez godzinę nie można połączyć się z panelem albo ani z panelem, ani przez SSH. Zobacz [Utracony dostęp](access.md#lost-access).

Jeśli strona mówi, że serwer nie ma wszystkich Twoich portów albo że ostatnia zmiana się nie udała, wybierz **Zastosuj ponownie reguły**. Najpierw zobaczysz, co to otwiera i zamyka.

## Kod, gdy coś się otwiera

Każda zmiana wprowadza na serwer całą listę. Dlatego zamknięcie portu albo **Zastosuj ponownie reguły** może przywrócić inną regułę, którą ktoś usunął, zmienił albo ograniczył tam przez `ufw`. Pytanie ją wymienia, a panel prosi wtedy o kod, tak jak przy otwieraniu portu, także jeśli te same adresy wpuszcza w tej chwili inna reguła. Prosi o niego również wtedy, gdy nie może tego ustalić, na przykład dlatego, że serwer nie odpowiada.

Zamknięcie portu wymaga kodu także wtedy, gdy ktoś ograniczył jego regułę przez `ufw limit`, a po usunięciu tej reguły inni mają dostęp bez tego ograniczenia, na przykład z powodu szerszej reguły. Pytanie o tym mówi. We wszystkich innych przypadkach zamknięcie portu nie wymaga kodu, jeśli serwer ma resztę Twojej listy bez zmian.

Jeśli nie masz pod ręką kodu, a port trzeba zamknąć od razu, zrób to przez SSH, na przykład poleceniem `sudo ufw delete allow 3000/tcp`. Strona mówi potem, że serwer nie ma wszystkich Twoich portów.

Jeśli ktoś zamknie port przez `ufw`, gdy jakaś zmiana jeszcze czeka, port zostaje zamknięty, a zmiana o tym mówi. Tak samo zostaje reguła, którą ktoś w tym czasie ograniczył, jeśli bez niej port byłby otwarty bez ograniczenia.

## Porty, których nie ma na Twojej liście

Porty w części **Spoza Twojej listy** otworzył panel, ale już ich nie zna, na przykład dlatego, że zainstalowano go od nowa. Pozostają otwarte, dopóki nie zdecydujesz: otwórz ten sam port ponownie, aby mieć go na swojej liście, albo wybierz **Usuń**, jeśli nikt go nie potrzebuje.

## Reguły spoza panelu

Jeśli na serwerze było używane `ufw`, te reguły są w części **Inne reguły**. Panel ich nie rusza. Każda, która kogoś wpuszcza, jest tam razem z tym, kto ma dostęp. Nie używaj obok `ufw` drugiej zapory, takiej jak firewalld albo plik nftables: takie zapory usuwają sobie nawzajem reguły.

Panel sprawdza reguły `ufw` dla połączeń z tym serwerem. Nie widzi:

- portów kontenerów i maszyn wirtualnych, na przykład z Dockera, Podmana albo libvirt, które zwykle omijają te reguły,
- reguł dla ruchu, który serwer tylko przekazuje dalej (`ufw route`),
- tego, co ktoś wpisał ręcznie do plików `ufw`, takich jak `/etc/ufw/before.rules`, albo do nftables,
- tego, czy inny program opróżnił reguły w jądrze, odkąd `ufw` je wczytało.

Jeśli otwarty jest port Dockera, który panel zauważy, **Stan** go wymienia. Aby nie wpuszczać innych, opublikuj port tylko dla tego serwera, na przykład `127.0.0.1:8080:80` zamiast `8080:80`, i użyj [odwrotnego proxy](sites.md#a-reverse-proxy).

Panel ma w nftables własną tabelę, `simple_panel`. Dotyczy ona tego, z czym mogą łączyć się witryny na tym serwerze, a nie tego, kto ma dostęp do serwera. Odmawia czegoś tylko witrynom, których [sieć jest zamknięta](sites.md#what-a-site-reaches), i notuje, z czym łączą się pozostałe. Dla innych programów niczego nie zmienia i nie zależy od niej żadna inna reguła. Jeśli coś ją usunie, panel ją przywróci.

Jeśli strona mówi, że zapora jest wyłączona, włączy ją to polecenie:

```sh
sudo simple-panel setup
```
