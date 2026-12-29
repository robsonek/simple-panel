# Logi

Zakładka **Logi** witryny pokazuje, co się w niej wydarzyło. Zajrzyj tam najpierw, gdy strona pokazuje błąd.

## Szukanie przyczyny błędu

1. Otwórz witrynę i przejdź do zakładki **Logi**.
2. Wybierz **PHP** w polu **Log**. Jeśli strona jest pusta albo pokazuje 500, przyczyna jest zwykle tam.
3. Otwórz stronę, która nie działa, jeszcze raz w innym oknie. Log ładuje się na nowo co 5 sekund, a najnowszy wiersz jest na końcu.

Jeśli nic tam nie ma, zajrzyj do logu **Błędy nginx** i do logu samej aplikacji. Laravel ma go w `storage/logs` projektu.

## Logi witryny

- **Żądania:** każda strona i każdy plik, o które ktoś poprosił, z jego adresem i statusem odpowiedzi. 200 to sukces, 404 to nie znaleziono, a 500 i więcej to błędy.
- **Błędy nginx:** to, czego serwer WWW nie mógł zrobić.
- **PHP:** błędy i ostrzeżenia PHP.
- **Zadania crona, ostatnie uruchomienie:** to, co wypisało ostatnie uruchomienie każdego zadania crona.

To, co wypisuje [program, który działa cały czas](programs.md#the-output), jest na jego własnej stronie, do której prowadzi zakładka **Programy**.

**Tylko wiersze z tym tekstem** pokazuje na przykład wiersze z danym adresem albo ścieżką. Wielkość liter ma znaczenie. Znaki takie jak ␛ zastępują znaki sterujące, których nie da się wyszukać.

Pod treścią logu strona mówi, jeśli przeszukana została tylko część długiego logu, jeśli starsze wiersze zostały pominięte i jeśli czegoś nie dało się odczytać. Wynik zadania crona należy do witryny, która może sprawić, że nie da się go odczytać. „Log jest pusty” i „Żaden wiersz nie zawiera tego tekstu” pojawiają się tylko wtedy, gdy nic takiego nie zaszło. Ze starszych plików przeszukiwany jest tylko najnowszy.

## Starsze logi

Serwer przechowuje 14 starszych plików każdego logu, po jednym na każdy dzień. Log, który szybko rośnie, dostaje nowy plik wcześniej: po 100 MB, a log PHP po 25 MB. Czytaj je przez [SSH albo SFTP](ssh.md) jako użytkownik witryny, w katalogu, który podaje zakładka. Starsze logi nginx są skompresowane, a logi PHP nie:

```sh
ls /var/log/simple-panel/sites/example.com
zcat /var/log/simple-panel/sites/example.com/access.log.2.gz | tail
tail /var/log/simple-panel/sites/example.com/php.log.2
```

Logi PHP skompresowane przez wersję sprzed 0.3 zostają przez 14 dni, a potem są usuwane.

Logów nie ma w kopiach zapasowych.
