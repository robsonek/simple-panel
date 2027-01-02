# Wprowadzenie

SimplePanel zamienia czystego Debiana 13 w serwer witryn, którym zarządzasz w przeglądarce. Obsługuje witryny w PHP, witryny statyczne i odwrotne proxy, a każda z nich jest odizolowana od pozostałych.

Te strony mówią, jak to robić. Na końcu każdej strony panelu są: **Dokumentacja**, czyli te same strony dla zainstalowanej wersji, **Zgłoś problem**, **Strona projektu** i sama wersja. Prawie każda strona ma też na górze link **Pomoc** do części, która jej dotyczy.

## Od czego zacząć

1. [Zainstaluj panel](installation.md) i utwórz swoje konto.
2. Wykonaj [dwa kroki, które zabezpieczają serwer](installation.md#two-steps-that-make-the-server-safe).
3. [Dodaj witrynę](sites.md#adding-a-site). [WordPress](wordpress.md) i [Laravel](laravel.md) mają strony, które opisują każdy krok, a [Wdrożenia](deployment.md) mówią, jak jednym poleceniem przenieść na serwer nową wersję projektu. [Bazę danych](databases.md) w MariaDB albo PostgreSQL tworzysz na zakładce witryny. Witryna, która potrzebuje pamięci podręcznej albo kolejki, może mieć własnego [Redisa](redis.md) i [programy, które działają cały czas](programs.md), na przykład workera kolejki.
4. Zajrzyj do [kopii zapasowych](backups.md), żeby wiedzieć, co masz, gdy będą potrzebne.
5. Ustaw, żeby serwer [wysyłał Ci maila](notifications.md), gdy coś wymaga Twojej uwagi.

## Gdy coś teraz nie działa

- **Serwera już nie ma albo witryna jest uszkodzona:** przejdź do strony [Odzyskiwanie](recovery.md).
- **Nie możesz się zalogować:** zobacz [Utracony dostęp](access.md#lost-access).
- **Witryna pokazuje błąd:** zobacz [Gdy witryna nie działa](sites.md#if-a-site-does-not-work).
- **Dysk jest pełny:** zobacz [Pełny dysk](backups.md#the-disk-is-full).

## Czego panel nie robi

Nie ma serwera poczty, serwera DNS, menedżera plików, phpMyAdmina ani kont dla klientów. Każdy, kto może zalogować się do panelu, jest administratorem całego panelu. Panel jest po angielsku, czesku, francusku, hiszpańsku, niderlandzku, niemiecku, polsku, turecku, ukraińsku, włosku i portugalsku (w odmianie brazylijskiej i europejskiej), a te strony są po angielsku i po polsku. Natomiast instalator, polecenia na serwerze i niektóre komunikaty samego serwera są tylko po angielsku.

## Słowa używane na tych stronach

- **Na serwerze:** w sesji SSH jako administrator, który może używać `sudo`. To inne logowanie niż do witryny, zobacz [Dwa rodzaje logowania](ssh.md#two-kinds-of-logins).
- **Katalog witryny:** `/var/www/example.com`. Wszędzie zamiast `example.com` wpisz swoją domenę, a zamiast słów pisanych wielkimi literami, takich jak `ADDRESS` (adres), to, co oznaczają.
- **`nano`:** prosty edytor plików na serwerze. Zmień tekst, potem naciśnij Ctrl-O i Enter, aby go zapisać, i Ctrl-X, aby wyjść.
- **Jeśli polecenie pokazuje długi tekst i się nie kończy,** naciśnij `q`.
