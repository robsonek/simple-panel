# Zadania crona

Zadanie crona to polecenie, które serwer sam wykonuje dla witryny, na przykład co pięć minut albo co noc. Do czegoś, co ma działać cały czas, na przykład workera kolejki, użyj [programu](programs.md).

## Dodawanie zadania crona

1. Otwórz witrynę i przejdź do zakładki **Cron**.
2. Otwórz **Dodaj zadanie crona**. Wybierz jeden z harmonogramów w polu **Typowe harmonogramy** albo wpisz własny, zobacz [Jak zapisać harmonogram](#writing-a-schedule).
3. Wpisz polecenie, wybierz **Dalej** i potwierdź to kodem.
4. Wybierz **Uruchom teraz** obok zadania, co wymaga nowego kodu, a potem otwórz pod nim **Wynik i więcej**, aby zobaczyć, czy działa.

Polecenie to jeden wiersz, który `bash` wykonuje jako użytkownik witryny, w katalogu witryny. `php` to wersja PHP tej witryny. Dla witryny z WordPressem albo Laravelem zakładka ma link, który wypełnia formularz zadaniem, jakiego potrzebują, dopóki tego zadania nie ma na liście. Sam link niczego nie zmienia: sprawdzasz zadanie i potwierdzasz je jak każde inne.

Nie wpisuj do polecenia haseł. Widzą je wszyscy administratorzy i zostaje ono w logach panelu. Miejsce haseł jest w pliku witryny, poza katalogiem publicznym.

## Jak zapisać harmonogram

Harmonogram ma pięć pól: minuta, godzina, dzień miesiąca, miesiąc i dzień tygodnia. `*` oznacza każdą wartość.

| Harmonogram | Kiedy się uruchamia |
|---|---|
| `*/10 * * * *` | co 10 minut |
| `30 2 * * *` | codziennie o 02:30 |
| `0 8 * * 1` | w każdy poniedziałek o 08:00 |
| `0 6-18 * * *` | co godzinę od 06:00 do 18:00 |
| `0 0 1 * *` | pierwszego dnia każdego miesiąca |

Godziny są w strefie czasowej serwera, którą podaje zakładka.

## Co się wydarzyło

Każde zadanie ma wiersz: kiedy się uruchamia, kiedy ruszy następnym razem i jak skończyło się ostatnie uruchomienie. Pod nim, w **Wynik i więcej**, jest to, co wypisało ostatnie uruchomienie, najwyżej ostatnie 64 KB, i przyciski do zmian. Gdy zadanie działa, wynik wciąż ładuje się na nowo, dopóki jest rozwinięty. Sam wiersz pozostaje taki, jaki był przy ładowaniu strony.

- **Zadanie, które jeszcze działa, nie uruchamia się drugi raz**, chyba że na to pozwolisz, zobacz niżej. Jeśli zadanie na każdą minutę potrzebuje trzech minut, uruchomienia pomiędzy nimi są pomijane.
- **„Nie dało się uruchomić”:** polecenie w ogóle nie ruszyło. To, co jest po słowach „W zapisie jest”, pochodzi z pliku, do którego może pisać sama witryna, więc nie wykonuj żadnych próśb, które się tam znajdą.
- **„Nie udało się, kod wyjścia 127”:** nie znaleziono polecenia. Sprawdź, jak jest zapisane.
- **„Przerwane przez SIGKILL”:** zadanie zajęło za dużo pamięci albo ktoś je zatrzymał.
- **„Nie wiadomo, jak się skończyło”:** serwer uruchomił się ponownie w trakcie zadania albo ktoś je zatrzymał.
- **„Nie ma pewności”:** ostatnie zapisane uruchomienie się powiodło, ale późniejszego nie dało się wykonać albo zapisać. Wiersz poniżej mówi, co wie o tym serwer.
- **„Miało się uruchomić ..., brak zapisu”:** zadanie miało ruszyć o tej porze i od tego czasu co najmniej raz jeszcze, a nie zostawiło żadnego śladu. Zobacz [Gdy zadanie się nie uruchamia](#if-a-job-does-not-start). Liczy się to od chwili, gdy cron został włączony albo zadania witryny zostały ostatnio zapisane, na przykład przy zmianie na zakładce albo w ustawieniach. Dlatego przy rzadkim zadaniu, na przykład raz w miesiącu, wychodzi to na jaw późno, a jeśli serwer jest uruchamiany ponownie częściej, to nigdy.
- **„Wykonano”, które nie jest zielone:** po tym uruchomieniu zadanie miało ruszyć ponownie i nie ma zapisu takiego uruchomienia, ale od tego czasu cron został włączony albo zadania zostały zapisane na nowo. Sprawdź ponownie po następnym uruchomieniu.
- **„Brak zapisanych uruchomień”:** zadanie jeszcze się nie uruchamiało albo jego zapisu już nie ma. Zapisy trzyma sama witryna, w `.sp/cron`, więc program witryny może je usunąć albo uszkodzić.
- **„następne uruchomienie: nie wiadomo”:** serwer nie odpowiada, nie wiadomo, jaką ma strefę czasową, żaden dzień nie pasuje do harmonogramu albo w następnym pasującym dniu zmienia się czas. W tym ostatnim przypadku zadanie uruchomi się tego dnia, ale panel nie przewiduje, o której.

Uruchomienie może trwać dowolnie długo. **Zatrzymaj** kończy takie, które się zawiesiło.

## Gdy zadanie się nie uruchamia

Gdy na godzinach, które pokazuje zakładka, nie można polegać, jest to na niej napisane:

- **„Witryna jest nadal wyłączona na serwerze”:** włączono ją w panelu, ale to się nie udało albo jeszcze czeka. Dopóki to się nie wykona, nie uruchamia się żadne zadanie witryny. Na górze strony jest operacja, która tego dotyczy, a jeśli się nie udała, także **Spróbuj ponownie**. Odwrotnie też bywa: witryna wyłączona tylko w panelu może nadal uruchamiać swoje zadania i zakładka mówi także o tym.
- **„The cron daemon is not running”:** cron nie działa, więc żadne zadanie żadnej witryny nie uruchamia się samo. Uruchom crona na stronie **Serwer** w części **Usługi**.
- **„To nie jest już takie, jak zostawił to panel”:** ktoś zmienił albo usunął na serwerze pliki zadań, na przykład tabelę w `/etc/cron.d`. Zadania mogą się wtedy uruchamiać o innych porach albo wcale. Panel zapisuje te pliki od nowa w ciągu sześciu godzin, a **Zastosuj ponownie zadania crona** robi to od razu. Ręczne zmiany wtedy przepadają: wprowadź je zamiast tego do zadań na zakładce.
- **„Niektóre zadania crona są na serwerze inne niż w panelu albo ich tam nie ma”:** jakaś zmiana tam nie dotarła. Wiersz zadania mówi, co ma serwer. **Zastosuj ponownie zadania crona** wprowadza listę na serwer.

Jeśli zakładka nie wymienia niczego z tej listy, a zadanie mimo to nie uruchomiło się o swojej porze, zajrzyj do logu crona na serwerze: `sudo journalctl -u cron --since today`. Po `sudo systemctl restart cron` cron czyta wszystkie tabele od nowa. Możliwe też, że zapis uruchomienia usunął program witryny, zobacz wyżej.

## Uruchomienia, które się nakładają

Z opcją **Uruchamiaj, nawet gdy poprzednie uruchomienie jeszcze trwa** zadanie rusza o każdej swojej porze, niezależnie od tego, co robią wcześniejsze uruchomienia. Ta opcja pasuje do zadania, które tylko sprawdza, co jest do zrobienia, na przykład schedulera Laravela. Nie nadaje się do takiego, które zrobiłoby tę samą pracę dwa razy, na przykład importu.

Jednocześnie może trwać najwyżej 10 uruchomień. Jeśli wszystkie jeszcze trwają, następne jest pomijane, a wiersz zadania mówi, kiedy to było. Zwykle znaczy to, że zadanie się zawiesza. Wszystkie uruchomienia dzielą pamięć witryny z jej PHP.

Wiersz i wynik dotyczą uruchomienia, które zaczęło się jako ostatnie. Wiersz mówi też, ile ich trwa.

## Zmienianie i zatrzymywanie zadań

**Zatrzymaj** jest obok zadania, w miejscu **Uruchom teraz**, i tylko wtedy, gdy zadanie działa. Pozostałe przyciski są w **Wynik i więcej**. **Zatrzymaj** i **Wyłącz** nie wymagają kodu, a wszystko inne tak.

- **Zatrzymaj** kończy uruchomienie, które trwa, a **Zatrzymaj wszystkie** każde z nich.
- **Wyłącz** zachowuje zadanie, ale harmonogram już go nie uruchamia. Uruchomienie, które trwa, nie jest zatrzymywane.
- **Edytuj** nie zatrzymuje uruchomienia, które trwa, chyba że zmieniasz to, czy uruchomienia mogą się nakładać.
- **Usuń** zatrzymuje je i usuwa zadanie.

Jeśli witryna jest wyłączona, jej zadania się nie uruchamiają. Witryna może mieć 50 zadań.

Na serwerze pliki tych zadań w `/etc/cron.d` mają daty liczone od 2000 roku, tak samo jak ten katalog. To celowe: cron porównuje tylko te daty, aby ustalić, co się zmieniło, i dzięki temu niczego nie przeoczy. Daty, które agent tam zastaje i zastępuje, zapisuje w swoim logu: `sudo journalctl -u simple-panel-agent`.

Zadania w części **Tylko na serwerze** zostają bez zmian, ale panel ich nie zna. Dzieje się tak, jeśli panel został zainstalowany od nowa albo usuwanie się nie udało: takie zadanie znika przy następnej zmianie dowolnego zadania, a pytanie przed nią je wymienia. Aby zmienić takie zadanie, dodaj je od nowa i usuń to z serwera.
