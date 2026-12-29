# Powiadomienia mailem

**Pulpit** wie, co wymaga Twojej uwagi, ale tylko wtedy, gdy na niego zajrzysz. Wystarczy jedno polecenie, a serwer będzie też wysyłać Ci maila, gdy coś nie działa, i kolejnego, gdy to minie. Te maile są po angielsku.

## Włączanie powiadomień

Potrzebujesz skrzynki u dowolnego dostawcy poczty i danych, których programy używają do wysyłania z niej maili: nazwy serwera poczty (SMTP), użytkownika i hasła. Dostawca podaje je w swojej pomocy, często pod nazwą „SMTP” lub „ustawienia programów pocztowych”. Wielu dostawców wymaga osobnego hasła dla każdego programu, czyli „hasła aplikacji”, i odrzuca to, którym logujesz się na ich stronie.

Wykonaj na serwerze:

```sh
sudo simple-panel notify setup
```

Polecenie pyta o to wszystko i o Twój adres, a potem wysyła testowy mail. Jeśli serwer poczty go nie przyjmie, polecenie mówi dlaczego i nic nie zostaje zapisane. Poszukaj testowego maila także w spamie.

Niech maile trafiają do skrzynki, która nie zależy od tego serwera. Jeśli jej domenę obsługuje ten serwer, mail o jego awarii może do Ciebie nie dotrzeć.

### W skrypcie

Hasło pochodzi z pliku albo ze standardowego wejścia, nigdy z argumentu, bo argumenty widzi każdy użytkownik serwera:

```sh
echo "$PASSWORD" | sudo simple-panel notify setup --non-interactive \
  --smtp-host smtp.example.com --smtp-user panel@example.com --password-file - --to you@example.com
```

Port to 587, chyba że podasz inny przez `--smtp-port`. Nadawcą maili jest użytkownik serwera poczty. Jeśli nie jest on adresem albo maile mają przychodzić z innego adresu, dodaj `--from`. Gdy później zmienisz ustawienia, nadawca zostaje ten sam, dopóki nie podasz innego użytkownika albo innego nadawcy.

## Co dostajesz

Mail wymienia to, co nowe, i podaje polecenie, które pomaga, jeśli takie jest. Program, który wysyła maile, sam zna te polecenia i od nikogo innego ich nie przyjmuje. Jeśli jakiegoś nie zna, mail mówi, że jest ono na pulpicie. Niżej jest to, co minęło, a potem to, co było już we wcześniejszym mailu i nadal trwa.

- **O pilnym problemie mail przychodzi po pięciu do dziesięciu minut,** na przykład gdy nie działa MariaDB. Na pulpicie takie problemy są czerwone. To, co trwa tylko chwilę, na przykład gdy aktualizacja uruchamia ponownie usługę, nie wywołuje maila.
- **O ostrzeżeniu mail przychodzi po pół godzinie.** Na pulpicie ostrzeżenia są pod nagłówkiem **Może poczekać**. To na przykład aktualizacja, która wymaga ponownego uruchomienia serwera.
- **O tym, co minęło, mail przychodzi po kwadransie,** w którym problem się nie pojawił. Jeśli do tego czasu z tą samą rzeczą dzieje się coś innego, na przykład usługa nie działała, a teraz jest wyłączona, mail o obu mówi dopiero wtedy, gdy oba miną.
- **O problemie, który trwa, dostajesz jeden mail,** i jeszcze jeden, jeśli się pogorszy. Nie ma przypomnień.
- **O tym, co wraca, dostajesz nowy mail.** Za trzecim razem w ciągu doby mail mówi, że problem pojawia się i znika. Potem dostaniesz już tylko jeden, gdy problemu nie będzie przez sześć godzin.
- **To, co zdarza się w tym samym czasie, jest w jednym mailu,** a w ciągu doby wychodzi najwyżej 20 maili. Dwa rodzaje się do tego nie liczą: pilne i pierwszy w ciągu doby o każdej witrynie. Reszta czeka i przychodzi później, jeśli nadal jest aktualna. Jeśli naraz pojawi się lub minie ponad 200 rzeczy, mail mówi, ile zostało, a następne maile je zawierają.
- **Jedna witryna nie może zużyć wszystkich Twoich maili.** Z powodu jednej witryny wychodzą najwyżej cztery na dobę, a sześć, jeśli część z nich jest pilna. Potem nic, co dotyczy tej witryny, nie wywołuje maila, dopóki od pierwszych nie minie doba. Mówi o tym ostatni mail, a reszta jest na pulpicie. To, co pilne dla serwera albo dla innej witryny, zawsze przychodzi w zwykłym czasie, cokolwiek robi witryna, do której ktoś się włamał. Jeśli w ciągu doby wyjdzie ponad trzydzieści maili o pilnych sprawach serwera, następne są zbierane, każdy przez pół godziny. Tylko gdy naraz przejętych jest ponad piętnaście witryn, pilne wiadomości o pozostałych mogą musieć poczekać. Te o serwerze nadal przychodzą.

To, czego nie udało się sprawdzić, nie liczy się ani jako problem, ani jako rozwiązane. Dopóki więc witryna jest zmieniana albo wyłączona, żaden mail nie mówi, że jej zepsuty program znów działa: przyjdzie dopiero wtedy, gdy uda się to sprawdzić. To, co tylko trwa, też nie wywołuje maila: kopia zapasowa, która zajmuje pół nocy, aktualizacja, która zatrzymuje usługę na kilka minut, przywracanie albo zamawianie certyfikatu. Jeśli czegoś nie da się ustalić przez sześć godzin, przychodzi o tym osobny mail.

W mailach jest też nieudana kopia zapasowa pojedynczej witryny. Jeśli witryna nie ma aktualnej kopii w żadnym miejscu, jest to pilne, zobacz [Gdy kopia się nie uda](backups.md#when-a-backup-fails).

Niektóre rzeczy są tylko na pulpicie i w żadnym mailu, na przykład nieudana lub przerwana zmiana zapory, zobacz [Cały serwer](status.md#the-whole-server). Nieudanego zadania crona nie ma na pulpicie, więc nie ma go też w mailu. Pokazują je strony witryny, a także [`simple-panel status`](status.md#the-whole-server) z jej domeną.

## Gdy serwer nie działa

Serwer, który jest wyłączony, nie ma połączenia z siecią albo ma zepsuty dysk, nie może niczego wysłać. Brak maila nie znaczy, że wszystko jest w porządku.

Jeśli musisz wiedzieć także o tym, niech serwera pilnuje coś z zewnątrz: usługa monitoringu, która co minutę otwiera jedną z Twoich witryn, albo Twój własny system, który wykonuje przez SSH [`simple-panel status`](status.md#an-account-that-may-only-look).

## Sprawdzanie, testowanie i zmiany

| Polecenie | Co robi |
|---|---|
| `sudo simple-panel notify show` | Mówi, dokąd idą maile, kiedy wyszedł ostatni i czy coś jest nie tak |
| `sudo simple-panel notify test` | Wysyła testowy mail z obecnymi ustawieniami |
| `sudo simple-panel notify setup` | Zmienia ustawienia. Zostaw odpowiedź pustą, aby zachować to, co jest |
| `sudo simple-panel notify off` | Wyłącza maile i usuwa hasło |

Strona **Serwer** pokazuje to samo w części **Więcej**, w wierszu **Powiadomienia**. W panelu nikt nie może tego zmienić, więc ten, kto przejmie konto w panelu, nie skieruje maili gdzie indziej ani nie odczyta hasła.

Jeśli podasz inny adres, pierwszy mail na ten adres wymienia wszystkie problemy, które są w tej chwili.

## Gdy maile nie przychodzą

Gdy przez kwadrans nie udaje się nic wysłać, pulpit ostrzega o tym i podaje, co odpowiedział serwer poczty. Serwer sam próbuje dalej: najpierw po pięciu minutach, potem coraz rzadziej, a w końcu co godzinę. Jeśli przez dobę nie ma żadnego maila, loguje się na serwerze poczty i zaraz się rozłącza, więc o zmienionym haśle dowiesz się, zanim mail będzie Ci potrzebny.

| Co podaje | Co pomaga |
|---|---|
| „does not accept the user with this password”: serwer poczty nie przyjmuje użytkownika z tym hasłem | Wielu dostawców wymaga hasła aplikacji. Utwórz je u dostawcy i wykonaj ponownie `sudo simple-panel notify setup` |
| „does not take mails from”: nie przyjmuje maili z podanego adresu | Nadawcą musi być adres skrzynki albo taki, o którym dostawca wie, że jest Twój |
| „cannot be reached”: nie można się z nim połączyć, albo „it did not answer in time”: nie odpowiedział na czas | Niektórzy dostawcy hostingu blokują porty do wysyłania maili. Spróbuj drugiego z portów 465 i 587 albo zapytaj dostawcę hostingu |
| „offers no encryption (STARTTLS) at this port”: na tym porcie nie oferuje szyfrowania | Użyj 465 albo 587. Bez szyfrowania serwer niczego nie wysyła |
| „it answers with more than any mail server has to say”: odpowiada więcej, niż ma do powiedzenia jakikolwiek serwer poczty, albo „the program that sends the mails has ended in the middle of an attempt”: program, który wysyła maile, zakończył się w połowie próby | Pod tym adresem jest coś innego niż serwer poczty albo coś stoi po drodze. Sprawdź nazwę i port |
| „does not offer an encryption that can be trusted”: nie oferuje szyfrowania, któremu można zaufać | Nazwa serwera poczty musi być tą z jego certyfikatu. Zwykle jest to nazwa, którą dostawca podaje w swojej pomocy |

Jeśli polecenie mówi, że testowy mail został przyjęty, ale nie możesz go znaleźć, jest w spamie albo później odrzucił go dostawca odbiorcy. Wiadomość o tym przychodzi wtedy mailem do nadawcy.

## Co jest w mailu

Nazwy Twoich witryn i to, co jest z nimi nie tak, więc dostawca poczty może to przeczytać. Nie ma w nim haseł, poleceń programów i zadań crona ani linków, które kogokolwiek wpuszczają. Fragmenty tekstu mogą pochodzić z witryny, na przykład błąd jej programu: adres, który zaczyna się tam od `http://` lub `https://`, jest zapisany tak, żeby programy pocztowe nie zrobiły z niego linku. Wiele z nich robi go jednak nawet z samej nazwy, takiej jak `example.com`.

Maile wysyła osobny program z własnym użytkownikiem, `simple-panel-notify`. Ma on hasło do serwera poczty i dostęp do sieci, ale nie widzi ani witryn, ani bazy danych panelu, ani kopii zapasowych. Hasło jest w pliku `/etc/simple-panel/notify.json`, który może odczytać tylko root.

Tego pliku nie ma w kopiach zapasowych panelu. Po [odzyskaniu witryn](recovery.md#after-a-recovery) na innym serwerze wykonaj tam `sudo simple-panel notify setup`.

Maile, które wysyłają Twoje witryny, nie mają z tym nic wspólnego.
