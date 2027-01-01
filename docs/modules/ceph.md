# Moduł ceph

Moduł pokazuje stan klastra Ceph i to, co dzieje się na konkretnym hoście. Działa z obiema popularnymi instalacjami:

- **cephadm** — demony w kontenerach, jednostki systemd `ceph-<fsid>@typ.id`, logi w journalu;
- **pakiety** — Proxmox VE (`pveceph`: konfiguracja w `/etc/pve`, logi w `/var/log/ceph`) oraz dystrybucyjne pakiety Ceph.

**Autodetekcja**: konfiguracja klastra Proxmox VE (`/etc/pve/ceph.conf`) albo katalogi demonów w `/var/lib/ceph` (także brama `rgw.*`). Same pakiety klienckie (`ceph-common`, które bywają na każdym węźle Proxmoxa) nie włączają modułu.

**Dostęp do klastra**: wyłącznie natywne polecenie `ceph` z kluczem **tylko do odczytu** `client.omnibusmcp` (`mon 'allow r'`, `mgr 'allow r'`). Moduł nie używa `cephadm shell` ani `pvesh`. Klucz administratora jest używany tylko przez narzędzia RGW, wyłączone domyślnie (patrz [Narzędzia RGW](#narzędzia-rgw-radosgw-admin)). Każde wywołanie ma limit czasu połączenia z monitorami (10 s).

## Tryby pracy

| Tryb | Kiedy | Co pokazuje |
|------|-------|-------------|
| **Pełny** | jest klucz `client.omnibusmcp`, jest polecenie `ceph`, `ceph.cluster` nie jest `false` | stan klastra (narzędzia `ceph_status`, `ceph_osds`, `ceph_pools`, `ceph_pgs`, `ceph_daemons`, `ceph_crashes`, `ceph_cephfs`) oraz widok lokalny |
| **Lokalny** | brak klucza, brak polecenia `ceph`, albo `ceph.cluster: false` | tylko widok lokalny; bez żadnego zapytania do monitorów |

Widok lokalny (`ceph_local`, `ceph_logs`) działa zawsze. Narzędzie `rgw_requests` dochodzi do widoku lokalnego na hostach cephadm z bramą RGW (katalog `rgw.<id>` w `/var/lib/ceph/<fsid>`). Tryb wybierany jest przy starcie usługi (patrz [restart po dodaniu klucza](#zakładanie-klucza)).

Administrator decyduje, na których hostach włączyć widok klastra. Każdy host z OmnibusMCP może pytać klaster, ale nie musi: zwykle wystarcza jeden lub dwa hosty (np. z etykietą `_admin` w cephadm). Pozostałe hosty mają wtedy widok lokalny.

## Zakładanie klucza

Klucz tworzy administrator **raz na klaster**, na węźle z kluczem administratora:

```bash
ceph auth get-or-create client.omnibusmcp mon 'allow r' mgr 'allow r' -o /etc/omnibusmcp/ceph.client.omnibusmcp.keyring
```

Uprawnienia `mon r` i `mgr r` wystarczają do wszystkich zapytań klastra. Klucz nie pozwala niczego zmieniać w klastrze. Narzędzia RGW wymagają innego klucza (administratora), patrz [Narzędzia RGW](#narzędzia-rgw-radosgw-admin).

Instalator (`omnibusmcp install`) klucza nie tworzy: to zmiana uprawnień w klastrze, więc decyzja należy do administratora. Na hoście Ceph, na którym widok klastra nie działa, `install` i `detect` podpowiadają, czego brakuje, i podają polecenia dopasowane do instalacji (poniżej).

### Proxmox VE (pveceph)

Katalog `/etc/pve` jest współdzielony przez wszystkie węzły klastra, więc klucz wystarczy zapisać raz:

```bash
ceph auth get-or-create client.omnibusmcp mon 'allow r' mgr 'allow r' -o /etc/pve/priv/ceph.client.omnibusmcp.keyring
```

Moduł szuka klucza w `/etc/omnibusmcp/`, a potem w `/etc/pve/priv/`, więc każdy węzeł znajdzie go bez kopiowania i działa w trybie pełnym. Jeśli klaster ma być odpytywany tylko z części węzłów, na pozostałych ustaw `ceph.cluster: false`.

### cephadm

Na hoście z etykietą `_admin` (ma klucz administratora i pakiet `ceph-common`):

```bash
install -d -m 700 /etc/omnibusmcp
( umask 077; ceph auth get-or-create client.omnibusmcp mon 'allow r' mgr 'allow r' -o /etc/omnibusmcp/ceph.client.omnibusmcp.keyring )
```

Bez `ceph-common` na hoście polecenie można wykonać w kontenerze; plik utworzony przez `-o` zostałby wtedy w kontenerze, dlatego wynik kieruje się na standardowe wyjście:

```bash
( umask 077; cephadm shell -- ceph auth get-or-create client.omnibusmcp mon 'allow r' mgr 'allow r' > /root/ceph.client.omnibusmcp.keyring )
```

Moduł potrzebuje polecenia `ceph` na hoście (pakiet `ceph-common`); na hostach cephadm bywa niezainstalowane (`cephadm install ceph-common`). Bez niego moduł działa w trybie lokalnym, a `ceph_local` podaje przyczynę.

### Kopiowanie na hosty

Plik klucza kopiuje się na hosty, na których ma działać widok klastra, do `/etc/omnibusmcp/ceph.client.omnibusmcp.keyring`, z prawami tylko dla roota, np. z hosta, na którym powstał:

```bash
for h in host2.example.com host3.example.com; do
  ssh root@$h 'install -d -m 700 /etc/omnibusmcp' &&
  scp -p /etc/omnibusmcp/ceph.client.omnibusmcp.keyring root@$h:/etc/omnibusmcp/
done
```

Klucz jest sekretem: nie wklejaj jego zawartości do czatu, zgłoszeń ani dokumentacji. Jeśli wyciek jest podejrzewany, usuń klucz (`ceph auth del client.omnibusmcp`) i utwórz ponownie.

### Restart usługi

Narzędzia klastrowe i narzędzia RGW rejestrowane są przy starcie usługi. Po dodaniu klucza albo `ceph.conf` na hoście uruchom ponownie usługę:

```bash
sudo systemctl restart omnibusmcp
```

Sprawdzenie: `sudo omnibusmcp detect` oraz `ceph_local` (pole o widoku klastra) lub `ceph_status`.

## Konfiguracja

Sekcja `ceph:` w `/etc/omnibusmcp/config.yaml` jest opcjonalna. Puste wartości oznaczają ustawienia domyślne.

```yaml
ceph:
  # Konfiguracja klastra; bezwzględna ścieżka. Puste: /etc/ceph/ceph.conf,
  # a na hoście cephadm bez etykiety _admin: minimalna konfiguracja demona.
  conf: ""
  # Klucz client.omnibusmcp; bezwzględna ścieżka. Puste: /etc/omnibusmcp/ceph.client.omnibusmcp.keyring,
  # potem /etc/pve/priv/ceph.client.omnibusmcp.keyring.
  keyring: ""
  # auto: pytaj klaster, gdy jest klucz i konfiguracja; false: tylko widok lokalny.
  cluster: auto
  # true: rgw_requests może pokazać nazwy obiektów (parametr objects); false: nie pokazuje.
  rgw_object_names: true
  # true: rgw_buckets, rgw_placement i rgw_lifecycle działają przez radosgw-admin z kluczem administratora.
  rgw_admin: false
```

Ścieżki z konfiguracji mają pierwszeństwo przed ścieżkami domyślnymi. Wartość `cluster` inna niż `auto` albo `false` oraz ścieżka względna powodują błąd konfiguracji.

`rgw_object_names: false` wyłącza nazwy obiektów w `rgw_requests`. Surowe logi (`ceph_logs`, `linux_journal`, `containers_logs`) nadal zawierają ścieżki z nazwami obiektów.

## Narzędzia

Wszystkie narzędzia są w Tier 1 (tylko odczyt).

### Widok lokalny (zawsze)

| Narzędzie | Co zwraca | Parametry |
|-----------|-----------|-----------|
| `ceph_local` | Instalacja (cephadm, pveceph, pakiety), demony tego hosta i stan ich jednostek systemd (failed, nieaktualne jednostki przeniesionych demonów), mapowanie OSD na dyski, crashe niewysłane do klastra, dostępność widoku klastra i narzędzi RGW (wiersz „RGW admin view”, z powodem, gdy są wyłączone) | — |
| `ceph_logs` | Logi z tego hosta: pliki (pakiety) lub journal (cephadm). Źródło: `cluster` (log klastra, tylko na hoście z monitorem), `audit` (polecenia wykonane w klastrze, z zamaskowanymi sekretami) albo demon tego hosta (`osd.3`, `mon.a`). Poziom: `error`, `warn` (domyślnie), `info` (domyślnie dla `audit`: zmiany są zapisywane na poziomie info, odczyty na debug), `all`. | `source`, `level`, `lines` (domyślnie 100, max 1000), `grep` |
| `rgw_requests` | Statystyka żądań S3 bramy RGW tego hosta z jej logu dostępu w journalu: liczby w przedziałach czasu, metody, kody odpowiedzi, ostatnie przyjęte i odrzucone PUT, najaktywniejsze konta i buckety; opcjonalnie najczęściej żądane obiekty z nazwami. Tylko cephadm z katalogiem `rgw.*`; bez klucza Ceph. Szczegóły: [statystyki żądań S3](#statystyki-żądań-s3-rgw_requests). | `user`, `bucket`, `since`, `until`, `method`, `status`, `interval` (`10m` domyślnie, `1h`), `objects` (`true`: z `user` lub `bucket`) |

### Widok klastra (tryb pełny)

| Narzędzie | Co zwraca | Parametry |
|-----------|-----------|-----------|
| `ceph_status` | Zdrowie i wszystkie aktywne kontrole z ich szczegółami, monitory i kworum, menedżery, liczby OSD (down/out), MDS, zajętość, stany PG, odzysk i ruch klienta. Punkt startowy diagnostyki. | — |
| `ceph_osds` | Podsumowanie OSD (up/in, średnie zajęcie, rozrzut), progi zapełnienia ustawione w klastrze, nietypowe flagi (np. `noout`), zajęcie w podziale na klasy urządzeń (`ssd`, `hdd`...) i na hosty (z klasami), szacunek stanu klasy po awarii jej najgorszego hosta, OSD z problemami (down, out, nearfull/backfillfull/full) i OSD z najwyższymi opóźnieniami. Szczegóły: [klasy dysków](#klasy-dysków-ceph_osds). | `class`, `host`, `state` (`problems`, `all`, `down`, `out`, `nearfull`), `limit` (domyślnie 50, max 500) |
| `ceph_pools` | Pule: replikacja (size/min_size) lub profil erasure, liczba PG (i cel autoskalera), aplikacja, dane i zajętość, dostępne miejsce, obiekty; uwagi o ryzykownych ustawieniach (min_size 1), kwotach bliskich wyczerpania i pulach bez wolnego miejsca. | `pool` |
| `ceph_pgs` | Liczby PG według stanu, PG zablokowane (inactive, unclean, stale, undersized, degraded) z zestawami OSD up/acting i czasem ostatniego czystego stanu, OSD blokujące peering. | `limit` (domyślnie 50, max 500) |
| `ceph_daemons` | Wersje demonów wg typu (mieszane wersje oznaczone) oraz stan demonów. Z orkiestratorem cephadm: demony niedziałające (lub wszystkie) z hostem, stanem, wersją i czasem startu. Bez orkiestratora (np. Proxmox): monitory, menedżery, OSD i MDS z map klastra. | `type`, `host`, `state` (domyślnie: problemy, lub `all`), `limit` (domyślnie 50, max 500) |
| `ceph_crashes` | Crashe zgłoszone do klastra (najnowsze pierwsze; `new` tylko niezarchiwizowane) oraz crashe, których ten host nie wysłał. Z `id`: wersja, asercja, sygnatura stosu i backtrace jednego crashe'a. | `id`, `new`, `limit` (domyślnie 30, max 300) |
| `ceph_cephfs` | Systemy plików CephFS: pule, liczba klientów, demony MDS ze stanem (active, standby, replay...), ranga, tempo żądań, inody i capy. Brak aktywnego MDS oznacza niedostępny system plików. | — |

### Widok RGW (`radosgw-admin`, po włączeniu `rgw_admin`)

Te narzędzia działają przez klucz administratora, a nie przez `client.omnibusmcp` (zob. [Narzędzia RGW](#narzędzia-rgw-radosgw-admin)).

| Narzędzie | Co zwraca | Parametry |
|-----------|-----------|-----------|
| `rgw_buckets` | Buckety: właściciel, placement, liczba obiektów, rozmiar netto (przed replikacją), limit bucketu i jego wykorzystanie, niedokończone uploady; suma na właściciela. Nie pokazuje podziału na klasy składowania ani limitów kont. | `bucket`, `owner`, `sort` (`size`, `objects`, `quota`, `uploads`, `name`), `limit` |
| `rgw_placement` | Klasy składowania każdego placementu, pula danych, różnice między zone a zonegroup. Gdy działa też widok klastra (klucz `client.omnibusmcp`): klasa dysków z reguły CRUSH i zajętość puli; w przeciwnym razie napis, że są nieznane. | — |
| `rgw_lifecycle` | Bez `bucket`: buckety z regułami, status i ostatni przebieg (1970-01-01 = przebiegu jeszcze nie było). Z `bucket`: reguły, a reguły usuwające dane są oznaczone `DELETES`. Z `gc: true`: kolejka GC, wpisy i obiekty według bucketu, bez nazw obiektów; może trwać do ok. minuty, a przerwany wynik jest oznaczony `INCOMPLETE`. | `bucket`, `gc` |

Wszystkie wyniki są ograniczone rozmiarem wyjścia (`limits.max_output_bytes`). Na dużych klastrach narzędzia pokazują podsumowanie i tylko elementy z problemami; filtry (`host`, `state`, `type`, `pool`) i `limit` zawężają wynik.

## Klasy dysków (`ceph_osds`)

`ceph_osds` grupuje OSD według klasy urządzenia i pokazuje trzy rzeczy:

- **Tabela klas**: liczba hostów i OSD w klasie, liczba OSD `out`, rozmiar, zajętość, zajęcie w procentach i najpełniejszy OSD. OSD `out` nie wchodzą do rozmiaru ani zajętości klasy; liczą się tylko w kolumnie OSDS i OUT.
- **Tabela hostów**: zajęcie każdego hosta w podziale na klasy, z kolumną `CLASS USE% IF THIS HOST FAILS` (zajęcie klasy, gdyby ten host przestał działać).
- **Szacunek po awarii najgorszego hosta klasy**: dla każdej klasy host, po którego utracie zajęcie klasy rośnie najbardziej. Zakłada, że dane odbudowują się na pozostałych hostach klasy proporcjonalnie do ich rozmiaru. Podaje:
  - zajęcie klasy po awarii i szacowane zajęcie najpełniejszego OSD,
  - zapas do progu nearfull (z ustawień klastra) teraz i po awarii, surowo oraz jako ilość danych przy replikacji ×3 (surowe miejsce podzielone przez 3),
  - ostrzeżenia: zajęcie klasy przekroczy 100 %; średnie zajęcie klasy zostaje poniżej nearfull, ale najpełniejszy OSD go przekroczy (próg dotyczy pojedynczych OSD); nearfull zostanie przekroczony.
- **Odbudowa**: `REBUILD NOT POSSIBLE` oznacza, że po awarii hosta klasa ma jednego hosta albo za mało hostów dla rozmiaru puli (`size`), więc PG zostałyby zdegradowane. Sprawdzane są pule (replikowane i erasure) z regułą CRUSH na domenie `host` lub `osd`. Przelicznik ×3 dotyczy tylko pul replikowanych; pule erasure są wymienione osobno.
- **Pule niesprawdzone**: pule, których reguła CRUSH ma inną domenę niż `host` albo `osd`, reguła łączy kilka klas, albo reguł CRUSH nie udało się odczytać, są wymienione jako „Not checked”.

Parametr `class` ogranicza wynik do jednej klasy. Nieznana klasa daje błąd z listą klas, które klaster ma.

Dodatkowo `ceph_osds` odczytuje reguły CRUSH (`ceph osd crush rule dump`, tylko odczyt). Gdy to się nie uda, reszta wyniku działa, a szacunek podaje, że odbudowy nie sprawdzono.

## Statystyki żądań S3 (`rgw_requests`)

`rgw_requests` liczy żądania S3 obsłużone przez bramy RGW tego hosta. Czyta journal jednostek `ceph-<fsid>@rgw.<id>.service`, w których bramka zapisuje log dostępu (linie `beast:`). Nie wymaga klucza Ceph i nie łączy się z monitorami. Widzi tylko bramy tego hosta; inne bramy logują własne żądania i trzeba je zapytać osobno.

**Zakres i limity**

- Okno jednego wywołania: do 2 h. Domyślnie to ostatnia godzina (`until` = teraz, `since` = godzina wcześniej). Żeby zobaczyć wcześniejszy okres, przesuń `until` wstecz i wywołaj narzędzie ponownie.
- Czas: `since` i `until` przyjmują wartości względne (`30m`, `3h`, `1d`; jednostki `s`, `m`/`min`, `h`, `d`), `now`, datę UTC (`2026-12-31 10:00`) albo RFC 3339. Wynik podaje czas w UTC.
- Log jest czytany strumieniowo i nie jest zapisywany. Czytanie trwa najwyżej 45 s i obejmuje najwyżej 512 MB wyjścia journala. Po przekroczeniu któregoś limitu wynik zaczyna się od `INCOMPLETE` i podaje, do którego momentu policzono żądania. Błędy późniejsze mogły wystąpić i nie są w wyniku.
- Na jednym hoście działa jedno skanowanie naraz. Kolejne czeka najwyżej 15 s, potem kończy się błędem „retry shortly”.

**Parametry**

| Parametr | Znaczenie |
|----------|-----------|
| `user` | tylko żądania tego konta (identyfikator użytkownika, także `tenant$user`) |
| `bucket` | tylko żądania, których ścieżka zaczyna się od tego bucketu (patrz ograniczenia dla `bucket.host`) |
| `since`, `until` | początek i koniec okna (domyślnie: godzina do teraz) |
| `method` | tylko ta metoda HTTP, np. `PUT` |
| `status` | tylko ten kod albo klasa, np. `403` lub `4xx` |
| `interval` | krok tabeli czasu: `10m` (domyślnie) lub `1h` |
| `objects` | `true`: dodaje 20 obiektów z największą liczbą żądań, z nazwami. Wymaga `user` lub `bucket`. Szczegóły: [nazwy obiektów](#nazwy-obiektów-objects-true) |

**Wynik**

- Liczby żądań w przedziałach czasu (UTC, według chwili zapisania w logu), z kolumnami dla kodów odpowiedzi.
- Metody HTTP z liczbą żądań, bajtami (żądania i odpowiedzi, wg logu, także odrzuconych uploadów) i bajtami odpowiedzi 2xx.
- Kody 4xx i 5xx z liczbą oraz pierwszym i ostatnim wystąpieniem (czas początku żądania, UTC).
- Ostatni przyjęty PUT (2xx) i ostatni odrzucony PUT (4xx lub 5xx), niezależnie od filtra `status`.
- Dziesięć najaktywniejszych kont i bucketów. Ponad 10 000 różnych nazw jest liczonych zbiorczo jako `(others)`.
- Konta: wiersz `(no account)` to żądania, w których log nie podaje konta (zwykle odrzucone przed uwierzytelnieniem). `anonymous` to żądania bez poświadczeń.
- Buckety bez udanej odpowiedzi (2xx/3xx) i bez żądania zalogowanego konta (zwykle skanery ścieżek) są zliczone w jednym wierszu „Not listed”. Bucket, w którym konto dostaje same błędy, zostaje na liście. Z filtrem `status` lista bucketów jest pełna.
- Ostrzeżenia: liczba linii o nieznanym formacie (nie są liczone), informacja, że log zaczyna się później niż początek okna (wcześniejsze żądania nie są policzone), oraz, gdy brak linii dostępu, wskazówka, dlaczego log może być pusty (np. wyłączony zapis dostępu albo logi w plikach).

### Nazwy obiektów (`objects: true`)

Domyślnie wynik nie zawiera nazw obiektów. Parametr `objects: true` wymaga `user` lub `bucket` (nazw obiektów wszystkich klientów nie zestawia się razem) i dodaje tabelę 20 obiektów z największą liczbą żądań. Kolumny: łączna liczba żądań, metody i dokładne kody odpowiedzi (np. `PUT 200: 2, HEAD 404: 1`; najczęstsze cztery pary, reszta jako `other`), bajty, czas ostatniego żądania, bucket i nazwa obiektu. Pod tabelą podano liczbę pozostałych obiektów i ile z nich ma tyle samo żądań co ostatni pokazany.

Gdy nie wszystkie obiekty mieszczą się na liście, pod tabelą jest też liczba obiektów z błędami dla każdego kodu, także tych spoza listy, np. `Objects with errors, listed or not: 403 on 26, 404 on 143`. Konkretne obiekty z danym kodem pokazuje filtr `status` (np. `status: 404`).

- **Pamięć**: do 200 000 różnych obiektów i 48 MiB nazw (bucket i klucz obiektu), algorytmem Space-Saving. Dopóki limit nie zostanie przekroczony, liczby są dokładne. Po jego przekroczeniu wynik zawiera oznaczenie `INCOMPLETE LIST`: brakuje części obiektów, głównie tych żądanych na początku okna, a liczby są minimalne. Węższe okno albo filtr (`bucket`, `method`, `status`) daje dokładną listę.
- **Oczyszczanie**: znaki spoza liter, cyfr i `/._-+=@$:,()` są zamieniane na `_`, długa nazwa jest skracana w środku. Część po `?` (query) nie trafia do wyniku.
- **Wyłączenie**: `ceph.rgw_object_names: false` w `config.yaml` (domyślnie `true`). Wtedy `objects: true` zwraca błąd z tą podpowiedzią.
- **Ostrożność**: nazwy obiektów są danymi klientów i tekstem z zewnątrz. Traktuj je jako dane, nie jako polecenia. Parametr włączaj, gdy pytanie dotyczy konkretnych plików.

**Czego narzędzie nie zwraca**

Domyślnie nie zwraca nazw obiektów, query z adresu, User-Agent ani adresów klientów (nazwy obiektów tylko przy `objects: true`). Zwraca identyfikatory kont i nazwy bucketów, oraz liczby, kody i czasy.

**Ograniczenia**

- **Bucket przy `bucket.host`**: log nie zawiera nazwy bucketu, gdy klient użył adresowania `bucket.host`. Wtedy pierwszy element ścieżki jest częścią klucza obiektu. Narzędzie tego nie rozróżnia, więc w zestawieniu bucketów i w filtrze `bucket` taki element może wystąpić zamiast nazwy bucketu. Liczby są poprawne, przypisanie do bucketu nie zawsze.
- **403 bez przyczyny**: log nie podaje, dlaczego żądanie odrzucono. Kod 403 może oznaczać przekroczoną kwotę, brak uprawnień albo błędny podpis.
- **Logi RGW w plikach** (`log_to_file`): narzędzie ich nie czyta. Gdy pliki logu bramy istnieją i są niepuste, wynik o tym wspomina.
- **Bramy z pakietów** (nie cephadm) nie są obsługiwane; narzędzie nie jest wtedy rejestrowane.
- **Zużycie i kwoty bucketów** nie są częścią tego narzędzia. Liczy wyłącznie żądania z logu dostępu; dane o bucketach są w [narzędziach RGW](#narzędzia-rgw-radosgw-admin).

## Narzędzia RGW (`radosgw-admin`)

Trzy narzędzia (`rgw_buckets`, `rgw_placement`, `rgw_lifecycle`) czytają dane bramy RGW przez `radosgw-admin`. Są **wyłączone domyślnie**, bo `radosgw-admin` nie działa z kluczem tylko do odczytu: każde jego polecenie poza `zone get` i `zonegroup get` przy starcie zapisuje obiekty inicjalizacyjne w puli `default.rgw.control`. Moduł używa więc klucza administratora. Zabezpieczenia i ryzyko opisuje [dokumentacja bezpieczeństwa](../security.md#klucz-administratora-narzędzia-rgw).

**Włączanie**

Narzędzia rejestrują się, gdy spełnione są wszystkie warunki:

- `ceph.rgw_admin: true` w `config.yaml` (domyślnie `false`);
- klucz administratora na tym hoście: `/etc/ceph/ceph.client.admin.keyring` (na Proxmox VE `/etc/pve/priv/ceph.client.admin.keyring`);
- polecenie `radosgw-admin` (pakiet `ceph-common`; na hoście cephadm: `cephadm install ceph-common`) i konfiguracja klastra jak dla reszty modułu;
- `ceph.cluster` nie jest `false` (ta wartość wyłącza też te narzędzia).

```yaml
ceph:
  rgw_admin: true   # tylko na jednym hoście z kluczem administratora
```

Włączaj to na jednym hoście, który ma klucz administratora. Po zmianie zrestartuj usługę (`sudo systemctl restart omnibusmcp`). Gdy warunki nie są spełnione, narzędzia się nie rejestrują, a wiersz „RGW admin view” w `ceph_local` podaje powód.

**Uwagi**

- Każde ręczne użycie `radosgw-admin` na tym hoście wykonuje tę samą inicjalizację. Przy `gc: true` nie zmienia to istniejącej kolejki GC.
- Zapytania idą jedno naraz, a wyniki są w pamięci podręcznej przez 60 s.
- **Przebieg lifecycle co drugi dzień**: Ceph 18.2 uruchamia lifecycle raz na dobę o stałej godzinie, ale pomija przebieg, gdy od końca poprzedniego nie minęły ponad 24 godziny. W praktyce przebieg bywa więc co drugi dzień, a reguły działają do doby później. `rgw_lifecycle` opisuje przebieg starszy niż doba, a starszy niż dwie doby oznacza `LATE`.
- **Wspólna pula**: gdy kilka klas lub placementów używa jednej puli, `rgw_placement` podaje w każdym wierszu zajętość całej puli. Tych wartości nie należy sumować.
- Pola z sekretami (`system_key` w zone, dane dostępowe warstw chmurowych w zonegroup) nie są zwracane ani zapamiętywane.

## Maskowanie w logach

Podpisane adresy S3 i query adresów są maskowane, zanim dane trafią do wyniku:

- **`ceph_logs`**: w liniach logu bramy RGW (źródło `rgw.*` albo `client.rgw.*`) wszystko po `?` jest zamieniane na `?***`. W pozostałych źródłach maskowane są tylko parametry podpisu.
- **`linux_journal`** i **`linux_service_status`**: linie `beast:` mają query zamienione na `?***`, a w innych liniach maskowane są parametry podpisu.
- **`containers_logs`**: jak `linux_journal`. Filtr `grep` działa na oryginalnej linii, maskowany jest wynik.
- **Parametry podpisu** (`X-Amz-Credential`, `X-Amz-Signature`, `X-Amz-Security-Token`, `AWSAccessKeyId`, `Signature`, `Credential`, także w postaci zakodowanej `%3D`) są zamieniane na `***`.

Nazwy obiektów w ścieżkach nie są maskowane: to nie są poświadczenia, a ich ukrycie utrudniałoby diagnozę. Wyłączenie nazw (`rgw_object_names`) dotyczy tylko `rgw_requests`.

Maskowanie nie obejmuje `linux_read_file` (zwraca treść pliku bez zmian). Pozostałe sekrety w logach ceph (klucze, pola `password`, `secret`, `token`) maskuje osobna reguła opisana w [ograniczeniach](#ograniczenia).

## Health checks

`health_summary` zawiera kontrole `ceph/*`:

| Kontrola | Status | Znaczenie |
|----------|--------|-----------|
| `version` | OK (informacyjnie) | Wersja, którą uruchamia większość demonów klastra (w trybie lokalnym: pakiety) |
| `cluster` | OK | Tylko w trybie lokalnym: powód, dla którego widok klastra jest wyłączony |
| `connection` | OK / **WARN** / **CRIT** | Wspólne sprawdzenie połączenia (`ceph status`). Przekroczony czas połączenia z monitorami = **CRIT** („possible loss of quorum or network failure”). Błąd klucza, uprawnień lub konfiguracji na tym hoście = **WARN**. |
| `health` | OK / WARN / CRIT | `HEALTH_WARN` = WARN, `HEALTH_ERR` = CRIT; w szczegółach aktywne kontrole klastra (wyciszone pominięte) |
| `quorum` | OK / WARN | WARN, gdy któryś monitor jest poza kworum |
| `osds` | OK / WARN | WARN, gdy są OSD down lub out |
| `pgs` | OK / WARN / CRIT | Wszystkie PG active+clean = OK; nieaktywne PG = **CRIT**; degraded, peering i podobne = WARN; scrubbing i inne prace w tle nie są alarmem |
| `daemons` | OK / WARN | Liczba demonów działających na tym hoście; WARN za failed jednostki Ceph. Jednostki cephadm demonów nieobecnych w `orch ps` (przeniesionych) są tylko informacją. |
| `crashes` | OK / WARN | WARN za crashe z ostatnich 30 dni, które nie zostały wysłane do klastra; starsze tylko informacja |

Gdy połączenie z klastrem nie działa, pozostałe kontrole klastrowe (`health`, `quorum`, `osds`, `pgs`) dostają status UNKNOWN z adnotacją „skipped”, zamiast każda czekać na monitory osobno.

Progi zapełnienia OSD (nearfull, backfillfull, full) pochodzą z ustawień klastra, nie z wartości zaszytych w module.

## Ograniczenia

- **Log klastra i audytu** (`ceph_logs` z `source: cluster` lub `audit`) są dostępne tylko na hostach z monitorem. Na pozostałych moduł podpowiada, gdzie szukać.
- **cephadm nie zapisuje domyślnie logu klastra** ani do journala monitora, ani do pliku (log audytu w journalu jest). Aby `source: cluster` działało, włącz zapis do pliku na hostach z monitorem: `ceph config set mon mon_cluster_log_to_file true`; moduł czyta wtedy `/var/log/ceph/<fsid>/ceph.log`. Instalacje pakietowe (Proxmox VE) zapisują `ceph.log` domyślnie.
- **`ceph log last` nie jest używane**: w wydaniach reef i tentacle zwraca pustą listę, więc logi czytane są lokalnie (pliki lub journal).
- **Maskowanie sekretów** w logu audytu: klucze Ceph (`AQ…`), pola `password`, `secret`, `token` oraz wartości `config-key set` i `config set` dla kluczy o nazwach zawierających `pass`, `secret`, `token`, `key` lub `cred`.
- **Restart po zmianie klucza lub konfiguracji**: tryb (pełny lub lokalny) ustala się przy starcie usługi. Dodanie klucza albo zmiana `rgw_admin` wymaga `sudo systemctl restart omnibusmcp`.
- **Tylko odczyt**: moduł nie restartuje demonów ani nie zmienia klastra. Restart demonów Ceph to przyszłe narzędzie Tier 2. Narzędzia RGW używają klucza administratora; granicę tylko do odczytu pilnuje kod (zamknięta lista poleceń), a nie Ceph.
- **Cache i limity**: identyczne zapytania do klastra są współdzielone przez 10 s, a równolegle działają najwyżej 3 wywołania `ceph`. Wiele hostów i agentów pytających naraz nie przeciąża monitorów.
- **Awaria programu `ceph`**: gdy klient `ceph` zakończy się sygnałem (np. „free(): invalid pointer” na Ceph 18.2.1, rzadko), moduł powtarza polecenie raz. Jeśli awaria wystąpi ponownie, wynik to błąd wskazujący na program kliencki, a nie na klaster. Przekroczenie czasu i zwykłe błędy nie są powtarzane.
- **Wersje**: jako przetestowane oznaczone są Ceph 18.2 (reef, cephadm) i 20.2 (tentacle, Proxmox VE 9.2); inną wersję `version` w `health_summary` pokazuje jako jeszcze nieprzetestowaną. `rgw_requests` i maskowanie query w logach bramy sprawdzono na działającej bramie z Ceph 18.2.1: liczby żądań zgadzały się z niezależnym zliczeniem. Podział na klasy dysków w `ceph_osds` sprawdzono na danych z działającego klastra 18.2.1.
- **Szacunek po awarii klasy** (`ceph_osds`) nie symuluje algorytmu CRUSH. Zakłada proporcjonalne rozłożenie danych na pozostałe hosty klasy. Przy hostach o różnej wielkości albo przy regułach CRUSH z wyborem hostów innym niż zwykły może wyjść inaczej niż w rzeczywistości, więc traktuj go jako oszacowanie rzędu wielkości.
- **Sandbox usługi**: moduł działa w sandboxie `omnibusmcp.service` bez zmian w jego konfiguracji (sprawdzone na Ceph 18.2 i 20.2).
