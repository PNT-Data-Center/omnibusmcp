# Bezpieczeństwo

## Jednorazowe lokalne CA (TLS)

Certyfikat serwera podpisuje lokalne CA utworzone wyłącznie w pamięci podczas `omnibusmcp tls generate`. **Klucz CA nie jest nigdzie zapisywany** — po podpisaniu przestaje istnieć.

- **Nikt nie wystawi innego certyfikatu pod tym CA**, także root na serwerze. Klient, który zaufał CA, ufa więc dokładnie jednemu certyfikatowi: serwera OmnibusMCP. Na serwerze zostaje tylko klucz samego certyfikatu (`key.pem`, 0600), który pozwala podszyć się jedynie pod ten serwer — tak jak każdy klucz TLS.
- **Brak ograniczeń nazw** (name constraints): bez klucza CA nie są potrzebne, a ograniczenia dla adresów IP są odrzucane przez natywnego Claude Code.
- **Adres `/ca.pem` bez tokenu**: certyfikat CA jest jawny (serwer wysyła go w każdym uzgadnianiu TLS), więc jego udostępnienie niczego nie ujawnia. Polecenia z `omnibusmcp tls client-setup` i strona `/` pobierają CA przez jeszcze niezweryfikowane połączenie (`curl -k`) i dodają je do zaufanych **bez sprawdzenia odcisku** (trust on first use). Serwer udostępnia wyłącznie CA utworzone przez OmnibusMCP, nigdy inny plik.
- **Ryzyko zaufania przy pierwszym pobraniu**: w chwili pobrania CA ktoś w sieci może podszyć się pod serwer (atak typu man-in-the-middle). Klient zaufa wtedy certyfikatowi atakującego, a zaufane CA nie ma ograniczeń nazw, więc dotyczy to dowolnego hosta, nie tylko serwera OmnibusMCP. Klucz CA OmnibusMCP jest niszczony, ale podrzucone CA miałoby klucz u atakującego. W sieci, której nie ufasz, najpierw pobierz CA ręcznie (`curl -k https://HOST:8765/ca.pem`), porównaj jego odcisk SHA-256 z odciskiem z konsoli serwera (`sudo omnibusmcp tls status`, odczyt przez SSH lub konsolę) i dopiero potem dodaj CA do zaufanych.
- **Odnowienie = nowe CA**: certyfikat jest ważny 5 lat; po odnowieniu klienci muszą zaufać nowemu CA (ponownie `client-setup`).
- **Nagłówki bezpieczeństwa strony HTML** (`/` dla przeglądarki): `Content-Security-Policy` z `default-src 'none'`, skrypt i styl dopuszczone wyłącznie przez skróty SHA-256 (bez `unsafe-inline`), `base-uri 'none'`, `form-action 'none'`, `frame-ancestors 'none'`; dodatkowo `X-Content-Type-Options: nosniff` i `Referrer-Policy: no-referrer`. Strona nie ładuje żadnych zewnętrznych zasobów, a treść jest escape'owana przez `html/template`. Skrypt służy tylko do kopiowania poleceń do schowka.
- **Certyfikaty z innego CA** (np. firmowego) nie są nigdy odnawiane ani zastępowane przez OmnibusMCP.

## Audyt

Każde wywołanie narzędzia jest logowane w `/var/log/omnibusmcp/audit.log` (format: JSON lines). Log zawiera:
- **timestamp**: czas wywołania (RFC 3339)
- **session_id**: ID sesji klienta (UUID)
- **tool_name**: nazwa narzędzia
- **arguments**: parametry w surowej formie JSON (od klienta)
- **status**: wynik autoryzacji i wykonania:
  - `ok`: narzędzie zwróciło sukces
  - `error`: narzędzie zwróciło błąd lub odrzuciło parametry walidacją schematu
  - `rejected`: błąd protokołu MCP (np. nieznane narzędzie, brak wymaganego parametru)
- **duration_ms**: czas wykonania
- **output_bytes**: rozmiar zwróconego wyjścia
- **error**: wiadomość błędu (jeśli status != ok)

**Czytanie audytu:**
```bash
# Ostatnie 50 wpisów
tail -50 /var/log/omnibusmcp/audit.log

# Filtry — wszystkie wpisy narzędzia linux_journal
grep '"tool_name":"linux_journal"' /var/log/omnibusmcp/audit.log

# Wszystkie błędy
grep '"status":"error"' /var/log/omnibusmcp/audit.log

# Sformatowany (wymaga jq)
jq . /var/log/omnibusmcp/audit.log | less
```

## Wykonanie poleceń — limit równoczesności

Każde polecenie działa w osobnym procesie, a procesy potomne i wątki oczekujące na nie wliczają się do limitu `TasksMax=256` jednostki systemd. Serwer uruchamia więc najwyżej 8 poleceń naraz. Kolejne czekają na wolny slot najwyżej tyle, ile wynosi ich timeout, a potem kończą się błędem „server busy: too many commands running at once, retry shortly”. Serwer nie przekracza wtedy limitu i nie przerywa pracy pod dużym obciążeniem (np. wiele równoległych `health_summary`). Limity modułów pozostają: `pvesh` — 2 równoczesne wywołania, `proxmox-backup-debug` — 4.

## Crontaby użytkowników — reguła prywatności

`linux_scheduled_jobs` pokazuje dla crontabów użytkowników (`/var/spool/cron/crontabs` na Debianie/Ubuntu, `/var/spool/cron` na RHEL/AlmaLinux) **tylko właściciela i liczbę wpisów, nigdy treść** — polecenia w crontabach mogą zawierać hasła i tokeny. Błędne polecenie w crontabie użytkownika administrator sprawdza ręcznie: `crontab -u <użytkownik> -l`. Tabele crona systemowego (`/etc/crontab`, `/etc/cron.d/`) są pokazywane w całości, bo i tak są czytelne przez `linux_read_file`.

## Maskowanie adresów S3 w logach

Podpisane adresy S3 (presigned URL i parametry `Authorization`) są credentials: ktoś, kto je zobaczy, może wykonać żądanie przed wygaśnięciem podpisu. Dlatego przed zwróceniem wyniku maskowane są:

- **`ceph_logs`** (źródła `rgw.*` i `client.rgw.*`): wszystko po `?` w liniach logu bramy, w pozostałych źródłach parametry podpisu;
- **`linux_journal`** i **`linux_service_status`**: query w liniach logu bramy (`beast:`) i parametry podpisu w pozostałych liniach;
- **`containers_logs`**: tak samo jak `linux_journal`, bo log bramy RGW trafia też do `docker logs`, gdy brama działa w kontenerze. Filtr `grep` dopasowuje oryginalną linię, a maskowany jest wynik.

Parametry podpisu (`X-Amz-Credential`, `X-Amz-Signature`, `X-Amz-Security-Token`, `AWSAccessKeyId`, `Signature`, `Credential`, także zakodowane jako `%3D`) są zamieniane na `***`. Wcześniej te narzędzia zwracały adresy bez zmian.

**Poza maskowaniem zostaje** `linux_read_file` (zwraca treść pliku bez zmian). Nie maskuje ono podpisanych adresów S3, więc nie wolno na nim polegać przy szukaniu takich danych.

### Statystyki żądań S3 (`rgw_requests`)

Narzędzie liczy żądania z logu dostępu bramy RGW. Domyślnie nie zwraca nazw obiektów, query adresu, User-Agent ani adresów klientów. Zwraca identyfikatory kont, nazwy bucketów, liczby, kody odpowiedzi i czasy.

Nazwy najczęściej żądanych obiektów (20 pozycji) wymagają jawnego `objects: true` przy `user` lub `bucket`. Nazwy są danymi klientów i tekstem z zewnątrz trafiającym do LLM, dlatego można je wyłączyć na hoście: `ceph.rgw_object_names: false` w `config.yaml`. Wyłączenie nie ukrywa nazw w surowych logach (`ceph_logs`, `linux_journal`, `containers_logs`), które zwracają ścieżki tak, jak zapisała je brama.

Jedno ograniczenie: przy adresowaniu `bucket.host` log nie zawiera nazwy bucketu, więc pierwszy element ścieżki (fragment klucza obiektu) może pojawić się jako nazwa bucketu. Szczegóły w [dokumentacji modułu ceph](modules/ceph.md#statystyki-żądań-s3-rgw_requests).

## Klucz administratora (narzędzia RGW)

Narzędzia `rgw_buckets`, `rgw_placement` i `rgw_lifecycle` używają `radosgw-admin` z kluczem administratora, bo `radosgw-admin` nie działa z kluczem tylko do odczytu. To najmocniejsze uprawnienie, jakie używa moduł, dlatego:

- **Domyślnie wyłączone**: `ceph.rgw_admin: false`. Włącza się je jawnie, na jednym hoście z kluczem administratora.
- **Zamknięta lista poleceń**: tylko `zone get`, `zonegroup get`, `bucket stats`, `lc list`, `lc get` i `gc list --include-all`, bez powłoki. Żadne z nich nie zmienia konfiguracji ani kolejki GC. Sam `radosgw-admin` przy starcie zapisuje jednak obiekty inicjalizacyjne w puli `default.rgw.control`.
- **Brak wpływu klienta na polecenie**: tekst od klienta MCP nie trafia do argumentów; nazwa bucketu dla `lc get` pochodzi z wyniku `lc list`.
- **Ograniczenia wykonania**: jedno wywołanie naraz, wynik w pamięci podręcznej 60 s.
- **Sekrety**: pola `system_key` (zone) i dane dostępowe warstw chmurowych (`tier_targets` zonegroup) nie są dekodowane ani zapamiętywane. Surowa odpowiedź nie trafia do błędów ani logów.
- **Ryzyko**: Ceph nie odróżni odczytu od zapisu dla tego klucza; granicę tworzy kod. Usługa działa jako root, więc klucz jest dla niej czytelny, a przejęcie procesu daje dostęp administratora do klastra. Klucza administratora nie kopiuj na inne hosty.

## Hardening Tier 1

Usługa działa jako root (świadoma decyzja); kompensacja poprzez zaostrzony hardening systemd:

**Capabilities** (ogromnie ograniczone):
```
CapabilityBoundingSet=CAP_DAC_READ_SEARCH CAP_SYS_PTRACE CAP_NET_BIND_SERVICE
AmbientCapabilities= (puste)
```
Wynik: `systemd-analyze security omnibusmcp.service` zwraca **2.4 OK** (wcześniej 7.5 EXPOSED). Proces wyświetla `CapEff=0x80404` (tylko 3 z 38 capabilities), `Seccomp=2`, `NoNewPrivs=1`.

**Sandbox**:
```
ProtectSystem=strict
ReadWritePaths=/var/log/omnibusmcp
PrivateDevices=yes
ProtectHome=read-only
PrivateTmp=yes
ProtectKernelLogs=yes
ProtectHostname=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
ProtectClock=yes
RestrictNamespaces=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
MemoryDenyWriteExecute=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service ~@privileged ~@resources
SystemCallErrorNumber=EPERM
UMask=0077
RestrictSUIDSGID=yes
RestrictRealtime=yes
LockPersonality=yes
MemoryMax=512M
TasksMax=256
NoNewPrivileges=yes
```

**Wyjątek: moduł hardware.** Na hostach z BMC i na fizycznych serwerach z dyskami `install` zapisuje drop-in `hardware.conf`, który mimo `PrivateDevices=yes` udostępnia usłudze wybrane urządzenia i, gdy trzeba, capabilities:
- BMC: `/dev/ipmi0` (`rw`), bez capabilities;
- dyski za kontrolerem MegaRAID/PERC: `/dev/megaraid_sas_ioctl_node` (`rw`) i CAP_SYS_ADMIN;
- dyski SATA/SAS podłączone bezpośrednio: odczyt urządzeń `sd` (`DeviceAllow=block-sd r`), `PrivateDevices=no` z `DevicePolicy=closed`, CAP_SYS_RAWIO;
- NVMe: odczyt `char-nvme`; CAP_SYS_ADMIN tylko dla logu zdrowia.

Moduł wywołuje przez `ipmitool` i `smartctl` tylko stałe polecenia odczytu (szczegóły: [moduł hardware](modules/hardware.md)). Przez `/dev/ipmi0` ipmitool mógłby zmienić BMC, a z CAP_SYS_ADMIN procesowi usługi wolno by też zmienić konfigurację RAID. Dlatego CAP_SYS_ADMIN jest przyznawany tylko tam, gdzie SMART go wymaga, a przełącznik `hardware.smart_sys_admin: false` go wyłącza. Filtr wywołań systemowych (`@system-service`, bez `@privileged`) nadal blokuje m.in. montowanie, ładowanie modułów jądra i reboot. Drop-in jest składany z części i usuwany, gdy nic nie jest potrzebne, oraz przy `uninstall`.

**Ograniczenia dla przyszłych modułów**: Moduły wymagające specjalnych uprawnień (podman/cephadm, ping) będą wymagały świadomego poluzowania unitu (profil zależny od modułów/tieru).

## Dodatkowe warstwy bezpieczeństwa

- **Brak generycznego shella**: Każde narzędzie to konkretne polecenie ze stałymi argv — brak możliwości command injection.

- **Tiery dostępu**: Każde narzędzie deklaruje minimalny tier; client nie może przekroczyć ustawionego tieru.

- **Audyt**: Każde wywołanie logowane w `/var/log/omnibusmcp/audit.log` (patrz sekcja „Audyt" wyżej). Middleware MCP rejestruje także żądania **odrzucone** (nieznane narzędzia, błędy schematu).

- **Sekrety**:
  - Akceptujemy ryzyko, że odczyt konfiguracji/logów/docker inspect może zwrócić sekrety. Podpisane adresy S3 w logach są maskowane w wymienionych wyżej narzędziach, ale nie w `linux_read_file`.
  - **Odmowa dostępu do magazynów sekretów i kluczy prywatnych**: `linux_read_file` i `linux_list_dir` odbijają:
    - **Katalogi** `/etc/pve/priv/` (Proxmox: authkey.key, CA key, shadow.cfg, tfa.cfg, token.cfg), `/etc/ssl/private/`, `/etc/wireguard/`, `/etc/ipsec.d/private/`, `/etc/letsencrypt/{archive,keys}`, `/etc/NetworkManager/system-connections/`
    - **Dokładne ścieżki**: `/etc/shadow`, `/etc/gshadow`, `/etc/corosync/authkey`, `/etc/ipsec.secrets`
    - **Wzorce nazw**: `*.key` (klucze TLS/SSH), `*.keyring` (Ceph), `*_key` (klucze hosta)
    - **Treść**: Pliki zawierające blok `PRIVATE KEY-----` (PEM/OpenSSH) są odrzucane niezależnie od nazwy
    - **Symlinki**: Polityka sprawdzana na ścieżce żądanej i po rozwiązaniu, więc dowiązania nie mogą obejść blokady
  - **Odmowa odczytu własnych sekretów**: Dodatkowo blokujemy dostęp do:
    - Własnego **tokenu serwera**: `/etc/omnibusmcp/token` zawsze, także gdy serwer działa z inną konfiguracją (token z bieżącego `config.yaml` również)
    - Własnego **klucza TLS** (`/etc/omnibusmcp/tls.key` lub ścieżka z `config.yaml`)
  - To zmniejsza ryzyko przypadkowego wklejenia sekretów do raportu agenta. Administrator wciąż odpowiada za inne sekrety w zwykłych plikach konfiguracyjnych (aplikacji, docker secrets, itp.).

## Znane problemy

**B8 — Dostęp do sekretów Proxmox VE** (NAPRAWIONO 2026-09-30)

Była: Narzędzia `linux_read_file` i `linux_list_dir` miały dostęp do katalogu `/etc/pve/priv/`, który zawiera wrażliwe sekrety (authkey.key, pve-root-ca.key, shadow.cfg, tfa.cfg, token.cfg). Posiadacz tokenu OmnibusMCP mógł uzyskać pełną kontrolę nad Proxmoxem.

**Poprawka**: Wdrożona polityka odmowy dostępu — całkowite katalogi (`/etc/pve/priv/`, `/etc/ssl/private/`, `/etc/wireguard/`, `/etc/letsencrypt/`, itp.), wzorce nazw (`*.key`, `*.keyring`, `*_key`), dokładne ścieżki (`/etc/shadow`, `/etc/corosync/authkey`), oraz analiza treści (blok `PRIVATE KEY-----`). Rezolucja dowiązań symbolicznych chroni przed obejściem (np. `/root/.ssh/authorized_keys` → `/etc/pve/priv/` jest odrzucany).
