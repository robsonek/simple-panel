# Odzyskiwanie

Spokojnie: przywracanie nie usuwa żadnej kopii, a polecenia z tej strony możesz powtarzać, chyba że przy którymś jest napisane inaczej. Co masz do dyspozycji?

- **[Tylko zdalny magazyn i klucz odzyskiwania](#only-the-remote-storage)** — serwera już nie ma.
- **[Tylko stary dysk albo kopię katalogu `/var/backups/simple-panel`](#only-the-old-disk)** — serwera już nie ma, a zdalnego miejsca nie było.
- **[Serwer nadal działa, ale jedna witryna jest zepsuta](#one-site-is-broken)**

## Tylko zdalny magazyn

Potrzebujesz klucza odzyskiwania utraconego serwera i danych swojego magazynu: dla S3 są to endpoint, bucket, katalog i klucze, dla SFTP konto.

1. Jeśli stary serwer może jeszcze działać, wyłącz go. Dwa serwery nigdy nie mogą używać tego samego miejsca.

2. Przygotuj czysty serwer z Debianem 13 i miejscem na wszystkie witryny, a potem zainstaluj panel tak jak za pierwszym razem. Instalator pokaże nowy klucz odzyskiwania, który służy tylko do kopii na nowym serwerze.

3. Podłącz magazyn, podając to samo miejsce co na utraconym serwerze:

   ```sh
   sudo simple-panel backup setup
   ```

   - Polecenie pyta o klucz odzyskiwania (recovery key): wpisz klucz **utraconego** serwera. Wielkość liter, spacje i myślniki nie mają znaczenia.
   - Polecenie pyta, czy utworzyć nowe repozytorium (new repository): **przerwij, naciskając Ctrl-C.** Nie ma tam żadnych kopii, więc w adresie miejsca jest błąd. Wykonaj polecenie ponownie z właściwym miejscem.
   - Polecenie informuje, że jakiś serwer zostawił tam blokadę (lock), i podaje jego nazwę. Jeśli to stary serwer, przepadł on w trakcie tworzenia kopii: wpisz `yes`. Jeśli to inny, przerwij, naciskając Ctrl-C: albo w adresie miejsca jest błąd, albo tamten serwer też go używa. Dwa serwery nigdy nie mogą dzielić jednego miejsca, więc najpierw wyłącz kopie na tamtym, a potem wykonaj polecenie ponownie. Jeśli blokada jest uszkodzona i nie zawiera nazwy, wpisz `yes` tylko wtedy, gdy żaden inny serwer nie używa tego miejsca.
   - Przy SFTP polecenie pokazuje nowy klucz publiczny. Dodaj go po drugiej stronie.

   Na końcu wypisuje znalezione witryny z czasem ich ostatnich kopii.

   Nowy serwer nie usuwa żadnej z tych kopii, dopóki nie podasz, jak długo je przechowywać, zobacz [Po odzyskaniu](#after-a-recovery). Jeśli utracony serwer miał niczego tam nie usuwać, uruchom powyższą konfigurację jeszcze raz z `--append-only`.

4. Przywróć wszystkie witryny:

   ```sh
   sudo simple-panel backup restore --all
   ```

   Pierwsza witryna z bazą danych instaluje też MariaDB albo PostgreSQL, zależnie od potrzeby, co trwa minutę lub dwie. Jeśli jednej witryny nie uda się przywrócić, polecenie przechodzi do pozostałych. Ostatnie wiersze mówią, której to dotyczy i dlaczego. Usuń przyczynę i wykonaj polecenie ponownie.

5. Przejdź do części [Po odzyskaniu](#after-a-recovery).

## Tylko stary dysk

Potrzebujesz katalogu `/var/backups/simple-panel` ze starego serwera i jego klucza odzyskiwania. Jeśli masz cały dysk, klucz jest na nim.

1. Przygotuj czysty serwer z Debianem 13 i miejscem na kopie oraz wszystkie witryny, a potem zainstaluj panel tak jak za pierwszym razem.

2. Zamontuj na nim stary dysk albo skopiuj z niego katalog, tak żeby kopie były w `/mnt/var/backups/simple-panel`. Potem umieść je w miejscu nowych, pustych:

   ```sh
   sudo systemctl stop simple-panel-backup.timer
   sudo mv -T /var/backups/simple-panel /var/backups/simple-panel.new
   sudo cp -aT /mnt/var/backups/simple-panel /var/backups/simple-panel
   sudo chown -R root:root /var/backups/simple-panel
   ```

   Jeśli kopiowanie zostanie przerwane, wykonaj ponownie polecenie kopiowania, a po nim ostatnie polecenie. Niczego nie przenoś drugi raz.

3. Kopie potrzebują swojego starego klucza odzyskiwania. Jeśli masz cały dysk, skopiuj go:

   ```sh
   sudo cp /mnt/etc/simple-panel/backup/local.key /etc/simple-panel/backup/local.key
   ```

   W przeciwnym razie wpisz go do tego pliku zamiast klucza, który w nim jest. Wielkość liter, spacje i myślniki nie mają znaczenia:

   ```sh
   sudo nano /etc/simple-panel/backup/local.key
   ```

   W `nano` plik zapisują Ctrl-O i Enter, a Ctrl-X zamyka edytor.

4. Niech instalator sprawdzi jedno i drugie. Poinformuje, jeśli klucz nie pasuje, i włączy kopie z powrotem:

   ```sh
   sudo simple-panel setup
   ```

   Nie usuwa żadnej ze starych kopii, dopóki nie podasz, jak długo je przechowywać, zobacz [Po odzyskaniu](#after-a-recovery).

5. Przywróć wszystkie witryny:

   ```sh
   sudo simple-panel backup restore --all --from local
   ```

6. Gdy witryny już działają, usuń katalog odłożony na bok i dodaj zdalne miejsce:

   ```sh
   sudo rm -r /var/backups/simple-panel.new
   sudo simple-panel backup setup
   ```

7. Przejdź do części [Po odzyskaniu](#after-a-recovery).

## Jedna witryna jest zepsuta

W panelu otwórz witrynę, potem **Kopie zapasowe**, i przywróć kopię sprzed uszkodzenia. Jeśli panel nie działa, zrób to samo na serwerze. Najpierw sprawdź czasy, bo najnowsza kopia może już zawierać uszkodzenie:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd
```

Jeśli zniknął cały katalog witryny w `/var/www`, nie działa ani jedno, ani drugie, a komunikat mówi, co zrobić. Najpierw upewnij się, że dysk z tym katalogiem jest zamontowany (`findmnt`). Jeśli pliki naprawdę przepadły, utwórz pusty katalog, zastosuj ponownie ustawienia witryny w panelu (**Przegląd**), a dopiero potem ją przywróć:

```sh
sudo mkdir /var/www/shop.example.com
```

Najpierw zapisywany jest obecny stan, więc możesz do niego wrócić. Jeśli to się nie uda, bo dysk jest pełny, a obecny stan nie jest potrzebny, dodaj `--no-safety-backup`. Jeśli witryna została usunięta, drugie polecenie przywraca ją ze wszystkim. W panelu to samo robi strona **Kopie zapasowe**, zobacz [Usunięta witryna](backups.md#a-site-that-was-deleted).

## Po odzyskaniu

1. Otwórz **Witryny** w panelu. Są tam wszystkie. Aby obejrzeć witrynę przed zmianą DNS, dopisz ją do pliku `hosts` na swoim komputerze z adresem nowego serwera.

2. Skieruj DNS domen na nowy serwer. Certyfikaty z kopii działają, dopóki nie wygasną. Panel sam zamawia nowe, gdy tylko domeny prowadzą na ten serwer.

3. Otwórz ponownie swoje porty na stronie **Zapora**. Jeśli programy z innych miejsc miały [bezpośredni dostęp](databases.md#direct-access) do bazy danych, włącz go ponownie: potrzebują wtedy nowego hasła, a w przypadku PostgreSQL także nowego portu. Nowego portu potrzebuje też aplikacja za [odwrotnym proxy](sites.md#a-reverse-proxy), która używa PostgreSQL: pokazuje go zakładka **Bazy danych** jej witryny. Jeśli w `/etc/nginx/simple-panel.d` były Twoje własne dyrektywy nginx, weź je z kopii samego panelu, zobacz [niżej](#reading-a-backup-without-the-panel). Wybierz po dacie kopię utraconego serwera: najnowsza może pochodzić z nowego, który ich nie ma. Jeśli z panelem mogły połączyć się tylko niektóre adresy albo miał on przed sobą hasło, [ustaw to](access.md#a-password-in-front-of-the-panel) ponownie: nowy serwer nie ma ani jednego, ani drugiego.

4. **Zachowaj stary klucz odzyskiwania.** Podłączone miejsce używa go nadal, na stałe. Jeśli dane pochodzą ze zdalnego magazynu, masz teraz dwa klucze: stary do zdalnego miejsca i nowy do kopii na serwerze.

5. Jeśli utracony serwer wysyłał Ci maile o problemach, [skonfiguruj to](notifications.md#setting-them-up) także na nowym: hasła do serwera poczty nie ma w żadnej kopii.

6. Wkrótce obejrzyj każdą witrynę.

7. Gdy wszystkie witryny wróciły i działają, podaj, ile kopii przechowywać. Nowy serwer nie zna liczb z utraconego i do tego czasu niczego nie usuwa w miejscu ze starymi kopiami. **Kopie ponad te liczby są potem usuwane na zawsze**, na serwerze od razu, a w zdalnym miejscu przy następnej kopii, a później każdy dzień z nową kopią zajmuje miejsce jednego starego dnia, zobacz [Gdzie są kopie i jak długo](backups.md#where-backups-are-and-for-how-long). Jeśli nie masz pewności, podaj duże liczby; możesz je zmniejszyć w każdej chwili. Jeśli masz cały stary dysk, liczby z utraconego serwera są w `/mnt/etc/simple-panel/backup/retention`. Polecenie podaje, ile kopii zniknie w każdym miejscu i z kiedy jest najstarsza, i pyta, zanim cokolwiek zmieni. Skrypt musi podać `--yes`.

   ```sh
   sudo simple-panel backup retention --days 60 --weeks 8 --months 12
   ```

## Warto wiedzieć

- Przywracanie tworzy każdą witrynę z jej użytkownikiem, wersją PHP (jeśli jej brakuje, zostaje zainstalowana), certyfikatem, plikami, bazami danych w MariaDB i PostgreSQL, zadaniami crona, programami i kluczami SSH. Witryna, która miała [Redisa](redis.md#backups-and-restores), znów go ma, ale pustego, a pierwsza taka witryna go instaluje. Jeśli to niemożliwe, witryna wraca bez niego, a polecenie o tym informuje. Jeśli żadna inna witryna nie używa jeszcze tej wersji PHP, dodawane są też rozszerzenia ze strony **PHP**, które miała w chwili tworzenia kopii. W innym razie, a także gdy rozszerzenia były zainstalowane bezpośrednio na serwerze, polecenie wymienia te, których brakuje.
- Witryny usunięte celowo są pomijane, o ile ich ostatnia kopia jest w tym miejscu. Jeśli była tylko na utraconym serwerze albo jeśli witryna została usunięta z opcją `--without-backup`, wraca, a Ty możesz ją usunąć jeszcze raz. Dla pojedynczej witryny użyj `--site DOMAIN` zamiast `--all` albo strony **Kopie zapasowe** w panelu.
- Możesz bezpiecznie poczekać: kopie witryny, która nie została jeszcze przywrócona, zostają. Gdy podasz, jak długo przechowywać kopie, znikają tylko te, które są starsze niż podana liczba dni przed jej ostatnią kopią, chyba że zostają jako tygodniowe lub miesięczne, oraz kopie witryny, która była usunięta. Nie twórz jednak najpierw pustej witryny ręcznie i nie zostawiaj jej tak: panel robi wtedy kopie pustej witryny i po około dwóch tygodniach zajmują one miejsce prawdziwych, z wyjątkiem tygodniowych i miesięcznych, jeśli takie przechowujesz. Panel pyta, zanim utworzy witrynę, której kopie już istnieją.
- **Jeśli witryna została już utworzona ręcznie**, usuń ją i przywróć prawdziwą ze starszej kopii, bo najnowsze to kopie pustej witryny. W panelu strona **Kopie zapasowe** pokazuje ją potem na liście **Nie ma na tym serwerze**, a kopię wybierasz po dacie. Na serwerze `sudo simple-panel backup list --site DOMAIN` pokazuje wszystkie z datami i rozmiarami, a `sudo simple-panel backup restore --site DOMAIN --snapshot ID` przywraca jedną, z jej ustawieniami, zadaniami crona i kluczami SSH. Nie zwlekaj z tym. Jeśli pusta witryna została usunięta w panelu, powstała przy tym jej ostatnia kopia, a 14 dni później, albo po innej podanej przez Ciebie liczbie dni, znikają wszystkie kopie pod tą nazwą, także te z utraconego serwera. `backup restore --all` też nie przywraca prawdziwej: pomija usuniętą witrynę albo bierze najnowszą kopię.
- Nowy serwer potrzebuje też serwera SSH przygotowanego dla witryn, tak jak po instalacji. Inaczej klucze witryny są zapisane, ale nikt nie może się nimi do niej zalogować, dopóki to nie zostanie rozwiązane, a komunikat mówi, co zrobić.
- Witryna, która jest proxy do nazwy, a nie do adresu, potrzebuje na nowym serwerze serwera nazw, którego może używać nginx. Bez niego nie zostaje przywrócona, a komunikat mówi, co zrobić.
- Jeśli wersji PHP ze starej kopii nie da się już zainstalować, witryny nie można przywrócić takiej, jaka była. Utwórz ją ręcznie z nowszą wersją i weź pliki oraz bazy danych z kopii, zobacz niżej. Ustawienia, zadania crona, programy i klucze SSH trzeba wpisać od nowa; są w pliku `site.json` w kopii.

## Odczytywanie kopii bez panelu

Repozytoria to zwykłe repozytoria programu [restic](https://restic.net). Mając restic i klucz odzyskiwania, możesz je odczytać na dowolnym komputerze:

```sh
export RESTIC_PASSWORD='ABCDE-FGHIJ-...'
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY restore latest --host shop.example.com --target /tmp/shop
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots --host simple-panel
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY restore ID --target /tmp/panel
```

Wpisz klucz dokładnie tak, jak pokazał go instalator: wielkimi literami i z myślnikami. Dla SFTP miejsce ma postać `sftp:USER@HOST:DIRECTORY`:

```sh
restic -r sftp:USER@HOST:DIRECTORY snapshots
```

Host snapshotu to domena witryny albo `simple-panel` w przypadku samego panelu. Witryna ma `/files`, `/site.json` i każdą bazę danych jako `/databases/NAME.sql` z MariaDB albo `/databases/NAME.pgdump` z PostgreSQL, a panel `/panel`, `/config` i `/nginx`. W `site.json` i `/config` są klucze prywatne, więc uważaj, gdzie je umieszczasz.

Snapshot, w którym brakuje plików, bo nie dało się ich odczytać, jest oznaczony przez inny, z hostem `simple-panel-incomplete` i z ID tego wadliwego w tagu. Panel nigdy nie używa takiego wadliwego snapshotu. Jeśli przywracasz ręcznie, najpierw sprawdź tagi.

W plikach `/databases/NAME.sql` jest to, co zapisała witryna. **Wczytuj taki plik tylko jako użytkownik jej własnej bazy danych, a nigdy jako root MariaDB**: ktoś, kto włamał się do witryny, może ukryć w nim instrukcje, które wykonałyby się wtedy z pełnymi uprawnieniami. Ręcznie robi się to tak, jak zrobiłby to panel:

```sh
sudo cat /tmp/shop/databases/shop.sql | mariadb --sandbox --binary-mode --skip-local-infile --user=shop --password shop
```

Pliki `/databases/NAME.pgdump` tworzy `pg_dump` w swoim formacie „custom”, który czyta `pg_restore` z PostgreSQL 19 lub nowszego. Taki plik też wczytuj tylko jako użytkownik jej własnej bazy danych, a nigdy jako `postgres`. Najpierw potrzebna jest pusta baza danych z tym użytkownikiem: na serwerze z panelem utwórz ją na zakładce **Bazy danych** witryny. Każda witryna ma dostęp tylko do swojego PostgreSQL, więc skopiuj tam plik i wykonaj to polecenie jako użytkownik witryny, na przykład przez SSH. Pyta ono o hasło bazy danych:

```sh
/usr/lib/postgresql/19/bin/pg_restore --no-owner --no-privileges --exit-on-error --host=127.0.0.1 --username=shop --dbname=shop shop.pgdump
```

Jeśli zatrzyma się z błędem, w bazie jest tylko część danych. Usuń ją i zacznij od nowa z pustą. Jeśli ktoś ustawił coś na stałe przez `ALTER ROLE` albo `ALTER DATABASE`, na przykład `search_path`, nie ma tego w tym pliku, tylko w `site.json`, jako `Settings` tej bazy danych.

Dopóki serwer działa, możesz sprawdzić na nim klucz: `sudo cat /etc/simple-panel/backup/local.key` dla kopii na serwerze i `/etc/simple-panel/backup/remote.key` dla zdalnych. Różnią się tylko na serwerze, który przejął starsze repozytorium.

## Co zostało sprawdzone

Odzyskiwanie na nowym serwerze to test automatyczny (`TestDisasterRecovery`): jedna maszyna wirtualna jest konfigurowana, jej kopie trafiają na S3, a ona sama zostaje usunięta; kopie są zmieniane tak, żeby wyglądały na sprzed 60 dni; druga dostaje tylko dane serwera S3 i klucz odzyskiwania i wykonuje kroki opisane wyżej, z wyjątkiem DNS, a przed przywracaniem powstają na niej dwie kopie według harmonogramu; stary serwer przepada w trakcie usuwania zbędnych danych z repozytorium (prune), więc jego blokada nadal tam jest. Inny test robi to samo, mając tylko kopię katalogu `/var/backups/simple-panel`, a jeszcze inny odzyskuje serwer, którego dysk jest prawie pełny. Te testy biorą polecenia z tej strony. Testy przywracają też przez SFTP, usuwają witrynę i ją odzyskują, zapełniają dysk, psują magazyn, przerywają na siłę przywracanie w kilku miejscach i uruchamiają agenta ponownie w jego trakcie.

Serwerem S3 w testach jest [versitygw](https://github.com/versity/versitygw), a serwerem SFTP jest OpenSSH. Nie sprawdzono żadnego komercyjnego dostawcy ani blokady obiektów, wersjonowania i klucza tylko do dopisywania.
