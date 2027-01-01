# Certyfikaty

Dzięki certyfikatowi przeglądarki otwierają witrynę przez `https` bez ostrzeżenia. Panel zamawia go w Let's Encrypt dla każdej nowej witryny i sam go odnawia. Jeśli mimo to któryś ma się wkrótce skończyć, panel ostrzega Cię na stronie **Pulpit** i [mailem](notifications.md), bo Let's Encrypt do nikogo nie pisze.

## Skąd wziąć certyfikat

Skieruj DNS wszystkich nazw witryny na serwer i poczekaj. Panel co 15 minut sprawdza, czy prowadzą na ten serwer, i wtedy zamawia certyfikat. **Sprawdź i zamów teraz** na zakładce **Certyfikat** robi to od razu.

Do tego czasu witryna ma certyfikat, który serwer wystawił sam i przed którym przeglądarki ostrzegają. Tymczasem działa przez `http`. Gdy tylko jest zaufany certyfikat, odwiedzający, którzy wchodzą przez `http`, są kierowani na `https` pod nazwami, które w nim są.

Nazwa, która nie prowadzi na serwer, nie wstrzymuje pozostałych: dostają certyfikat bez niej, nawet jeśli jest to pierwsza nazwa witryny. Gdy już tu prowadzi, sama trafia do certyfikatu w ciągu około 15 minut.

## Co mówi zakładka

Jeśli pasuje kilka naraz, są tam wszystkie, najgorszy na początku. To samo mówi zakładka Przegląd tej witryny.

- **Ważny:** certyfikat obejmuje wszystkie nazwy witryny, a panel nie wie o niczym, co przeszkadzałoby w jego odnowieniu.
- **Samopodpisany:** serwer wystawił go sam, więc przeglądarki ostrzegają. Certyfikatu z Let's Encrypt jeszcze nie ma albo tak zostało wybrane.
- **Niekompletny:** niektórych nazw witryny nie ma w certyfikacie, więc przeglądarki tam ostrzegają. Zakładka mówi, których.
- **Przeglądarki ostrzegają:** dotyczy certyfikatu wgranego przez Ciebie, a powód jest obok, na przykład brakuje certyfikatu jego wystawcy.
- **Odwiedzający widzą błąd:** nazwa ma w Cloudflare włączone proxy, a Cloudflare nie ma dla niej certyfikatu. Zobacz [Gdy Cloudflare nie ma certyfikatu](#if-cloudflare-has-no-certificate).
- **Zamówienie się nie udało** i **Niemożliwe dla niektórych nazw:** co przeszkadza, jest napisane w części **Let's Encrypt**.
- **Wkrótce się kończy,** gdy zostało mniej niż 14 dni, i **Wygasł:** swój własny certyfikat wgraj ponownie. Certyfikat z Let's Encrypt powinien był się odnowić dużo wcześniej.
- **Jeszcze nieodnowiony:** certyfikat z Let's Encrypt odnawia się około 30 dni przed końcem, a ten się nie odnowił. Panel sam zamawia nowy około 22 dni przed końcem, a jeśli to się nie uda, zakładka o tym mówi. Jeśli nie chcesz czekać, poszukaj powodu na serwerze: `sudo tail -n 50 /var/log/letsencrypt/letsencrypt.log`.
- **Brak:** certyfikatu nie ma albo nie da się go odczytać. Naprawia to **Zastosuj ponownie ustawienia** na zakładce Przegląd, jeśli jest tam ten przycisk.
- **Jeszcze nieważny:** certyfikat zacznie obowiązywać dopiero później albo zegar serwera chodzi źle.
- **Nie wiadomo:** serwer nie odpowiada albo nie ma tej witryny.

## Gdy certyfikat się nie pojawia

Dopóki brakuje którejś nazwy, zakładka **Certyfikat** wymienia każdą z nich, razem z tym, co przeszkadza i co z tym zrobić. Oto typowe powody:

- **Nazwa nie ma rekordu DNS.** Utwórz rekord A z adresem serwera tam, gdzie zarządzasz DNS domeny. Łatwo zapomnieć o nazwie z `www`.
- **Nazwa prowadzi do innego serwera.** Popraw jej rekord A, a także rekord AAAA dla IPv6, jeśli go ma.
- **Port 80 jest zamknięty,** w zaporze Twojego dostawcy. Let's Encrypt go potrzebuje.
- **Nie potrzebujesz tej nazwy.** Usuń ją z pola **Inne nazwy (opcjonalnie)** na zakładce **Ustawienia**.

Nazwa, która jest w certyfikacie, zostaje w nim, gdy DNS zawodzi na chwilę albo gdy Let's Encrypt ją odrzuca. Kiedy panel musi zamówić następny certyfikat, dla innej nazwy albo przy odnowieniu, pomija tę nazwę tylko wtedy, gdy dwa kolejne sprawdzenia mówią, że prowadzi gdzie indziej, albo gdy obecny certyfikat ma się wkrótce skończyć. Jeśli zmienisz nazwy witryny albo wybierzesz **Sprawdź i zamów teraz**, wystarcza jedno sprawdzenie.

Po nieudanym zamówieniu panel czeka dłużej, zanim sam spróbuje ponownie. Zakładka mówi, do kiedy. Zapisanie innych ustawień witryny też niczego nie zamawia. Jeśli witryna dostanie inne nazwy, panel zamawia od razu.

Let's Encrypt ma własne limity. Na dwa z nich można czasem trafić: pięć nieudanych sprawdzeń tej samej nazwy w ciągu godziny i pięć certyfikatów dla dokładnie tych samych nazw w ciągu tygodnia. Panel tego nie liczy. **Sprawdź i zamów teraz** za każdym razem pyta Let's Encrypt, a jeśli odmówi, widzisz jego odpowiedź i godzinę, od której przyjmie zamówienie, o ile ją poda. Do tego czasu panel sam nie zamawia niczego dla tych samych nazw.

## Gdy Cloudflare nie ma certyfikatu

Jeśli nazwa ma w Cloudflare włączone proxy, odwiedzający dostają certyfikat Cloudflare, a nie ten z Twojego serwera. Darmowy obejmuje tam tylko samą domenę i nazwy z jedną częścią przed nią, na przykład `shop.example.com`. Dla `www.shop.example.com` nie ma żadnego i przeglądarki pokazują błąd nawiązywania połączenia. Nie pomoże na to żadne ustawienie na Twoim serwerze ani „Full (strict)”.

Zrób jedno z tych:

- Użyj nazwy krótszej o jedną część, na przykład `www-shop.example.com`.
- Wyłącz dla tej nazwy proxy w Cloudflare (DNS only). Odwiedzający łączą się wtedy bezpośrednio z Twoim serwerem i dostają jego certyfikat.

Jeśli dopiero co dodano tę nazwę w Cloudflare, poczekaj kilka minut. Dopóki zakładka wymienia taką nazwę, panel sprawdza ją co 15 minut. Jeśli włączysz proxy później, wybierz **Sprawdź i zamów teraz**, żeby panel to sprawdził.

## Inny certyfikat

Wybierz **Zmień** obok **Wybrany**, a potem jeden z tych:

- **Let's Encrypt:** darmowy, ufają mu wszystkie przeglądarki. Mają go nowe witryny.
- **Twój własny certyfikat:** taki, który masz skądinąd. Wybierz **Wgraj** obok **Wgraj własny certyfikat**, wklej go razem z certyfikatami pośrednimi i kluczem prywatnym, wpisz kod i wybierz **Wgraj i używaj**. Nikt oprócz Ciebie go nie odnowi, a panel ostrzega 14 dni przed jego końcem.
- **Samopodpisany:** też szyfruje, ale przeglądarki przed nim ostrzegają, a odwiedzający, którzy wchodzą przez `http`, nie są kierowani na `https`. Jest do testów.

Zmiana wymaga kodu, także gdy wybierasz certyfikat wgrany już wcześniej. Nie wymaga go tylko przejście z certyfikatu **Samopodpisany** na Let's Encrypt. Dopóki Let's Encrypt nie wyda certyfikatu, witryna ma samopodpisany.

Panel nie zamawia certyfikatów wieloznacznych (wildcard), na przykład dla `*.example.com`. Jeśli taki jest Ci potrzebny, wgraj własny.

## Tylko https

Z opcją **Przeglądarki otwierają witrynę tylko przez https (HSTS)** na zakładce **Certyfikat** przeglądarka, która była już w witrynie, przez następne 30 dni wchodzi od razu przez `https`, nawet jeśli ktoś wpisze albo podlinkuje `http`. Nikt po drodze, na przykład w sieci publicznej, nie skieruje jej więc gdzie indziej. Opcja jest wyłączona, dopóki jej nie włączysz.

Nikt nie może cofnąć tego przeglądarkom, nawet wyłączając opcję. Bez ważnego certyfikatu nie otworzą wtedy witryny ani przez `https`, ani przez `http`, i nie pozwolą pominąć ostrzeżenia. Nie włączaj jej więc, jeśli witryna ma się przenieść na serwer bez `https`, a własny certyfikat odnawiaj na czas.

Dotyczy to nazw tej witryny na każdym porcie. Twój własny program bez `https` pod jedną z tych nazw, na przykład `http://example.com:8080`, potrzebuje innej nazwy albo otwieraj go pod adresem serwera.

Witryna mówi o tym przeglądarkom tylko wtedy, gdy odwiedzający, którzy wchodzą przez `http`, są kierowani na `https`. Jeśli to się skończy, na przykład dlatego, że certyfikat wygasł, zakładka o tym mówi. Przeglądarki, które już o tym wiedzą, pozostają przy `https`.

Wyłączenie tej opcji wymaga kodu. Wybranie certyfikatu **Samopodpisany** też ją kończy.

Jeśli Twoja aplikacja sama wysyła nagłówek `Strict-Transport-Security`, na jej stronach liczy się tylko ten. Zostaw wtedy opcję wyłączoną, bo inaczej obrazy i inne pliki mówią przeglądarkom coś innego niż strony. Zostaw ją wyłączoną także wtedy, gdy ten nagłówek jest w Twoim [własnym pliku](own-settings.md#directives-for-nginx): wysyłane byłyby oba, a liczy się tylko ten z panelu.

## Rodzaj klucza

Certyfikaty, które panel zamawia albo wystawia, mają klucz na krzywej eliptycznej P-384, zalecanej przez Let's Encrypt. Krzywa wybrana dla certyfikatu ręcznie w certbocie zostaje bez zmian.

## Certyfikat panelu

Panel dostaje go tak samo, jeśli ma domenę. Zobacz [Inna domena](access.md#another-domain).
