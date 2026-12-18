# Moduł hardware

Moduł pokazuje stan sprzętu serwera w trzech warstwach. Pierwsza to kontroler zarządzania (BMC, np. iDRAC w Dell PowerEdge, iLO w HPE): temperatury, wentylatory, zasilacze, napięcia, pamięć, dyski w slotach, rejestr zdarzeń sprzętowych, stan obudowy i zużycie energii. Druga to stan fizycznych dysków z SMART: wynik testu, atrybuty błędów, temperatura, zużycie SSD i historia self-testów. Trzecia to moduły pamięci RAM: sloty, rozmiar, typ, prędkość, producent i numer seryjny, zczytane z tabel SMBIOS firmware'u. Dodatkowo moduł podaje tożsamość serwera z firmware (producent, model, numer seryjny, BIOS), która nie wymaga BMC.

Moduł czyta BMC **lokalnie** przez interfejs IPMI (`/dev/ipmi0`) narzędziem `ipmitool`. Nie łączy się z BMC przez sieć i nie zna jego haseł. Dyski czyta narzędziem `smartctl` (pakiet smartmontools). Wszystkie narzędzia są w Tier 1 (tylko odczyt).

**Autodetekcja**: wpis SMBIOS typu 38 („IPMI Device Information”), interfejs w `/sys/class/ipmi` albo węzeł `/dev/ipmi0` (BMC), **albo** fizyczny host z dyskami SATA, SAS, NVMe lub za kontrolerem MegaRAID/PERC. Maszyny wirtualne zwykle nie mają BMC ani fizycznych dysków, więc moduł się nie włącza.

## Tryby pracy

| Część | Kiedy | Co pokazuje |
|-------|-------|-------------|
| **BMC** (`hardware_sensors`, `hardware_events`, kontrole `bmc`, `sensors`, `chassis`, `events`) | BMC jest wykryty, `hardware.ipmi` nie jest `false`, `ipmitool` jest zainstalowany, a usługa ma dostęp do `/dev/ipmi0` | czujniki, rejestr zdarzeń, obudowa i zasilanie |
| **Dyski** (`hardware_disks`, `hardware_disk`, kontrola `disks`) | fizyczny host z dyskami, `hardware.smart` nie jest `false`, `smartctl` jest zainstalowany | SMART każdego dysku, także za kontrolerem MegaRAID/PERC |
| **Pamięć** (`hardware_memory`) | moduł jest aktywny, a firmware opisuje sloty pamięci (wpisy SMBIOS typu 17) | moduły w slotach, pojemność, prędkość, błędy konfiguracji; bez kontroli zdrowia (błędy ECC są w `hardware_events`) |
| **Tożsamość** (`hardware_overview`, zawsze) | zawsze | DMI, a także stan BMC, dysków i pamięci albo wyjaśnienie, czego brakuje |

Tryb ustalany jest przy starcie usługi. Po zainstalowaniu `ipmitool` lub `smartctl`, albo po zmianie dostępu do urządzenia, trzeba zrestartować usługę (`sudo systemctl restart omnibusmcp`). Narzędzia dysków pojawiają się w liście dopiero wtedy, gdy `smartctl` jest dostępny; bez niego kontrola `disks` podaje przyczynę jako WARN.

## Wymagania

- **BMC** w serwerze z włączonym interfejsem IPMI w BIOS/BMC. Moduł używa lokalnego interfejsu, więc IPMI over LAN nie jest potrzebne.
- **Sterownik** `ipmi_devintf` (tworzy `/dev/ipmi0`). Sterownik interfejsu (`ipmi_si`, zwykle ładowany przez jądro automatycznie) musi widzieć BMC; sprawdza się to przez `ls /sys/class/ipmi`.
- **Pakiet `ipmitool`** z repozytorium dystrybucji (Debian/Ubuntu: `apt install ipmitool`, AlmaLinux/RHEL: `dnf install ipmitool`, SUSE: `zypper install ipmitool`).
- **Dyski**: fizyczny serwer z dyskami SATA lub SAS (na kontrolerze AHCI, HBA albo MegaRAID/PERC) albo NVMe.
- **Pakiet `smartmontools`** (`smartctl`) z repozytorium dystrybucji (`apt install smartmontools`, `dnf install smartmontools`, `zypper install smartmontools`).
- **Pamięć**: nic dodatkowego. Moduł czyta pliki `/sys/firmware/dmi/entries/<typ>-<n>/raw` (jądro udostępnia je tylko do odczytu dla root; usługa działa jako root) i parsuje tabele SMBIOS w procesie. Nie potrzebuje `dmidecode`, pakietów ani zmian w drop-in. Nie wymaga też dodatkowych capabilities.

Przetestowane: Dell PowerEdge R740 (iDRAC 9, firmware 7.00, SMBIOS 3.2) z pełnym zestawem narzędzi BMC; Dell PowerEdge R720 (iDRAC 7, kontroler PERC H710/H810, SMBIOS 2.7) z pełnym zestawem narzędzi BMC. Pamięć z tabel SMBIOS przetestowana na obu tych serwerach, także przy działającej usłudze z produkcyjnym hardeningiem systemd. SMART za kontrolerem MegaRAID/PERC przetestowany na dwóch serwerach Dell: z PERC H710/H810 i dyskami SATA (HDD i SSD, smartctl 7.4) oraz z PERC i dyskami SAS SSD (smartctl 7.5). Dyski podłączone bezpośrednio (SATA/SAS na AHCI/HBA) i NVMe nie były testowane na sprzęcie; zob. [Ograniczenia](#ograniczenia).

## Instalacja i uprawnienia

Na hoście z BMC albo fizycznym hostem z dyskami `omnibusmcp install` (i `upgrade`, który wywołuje install nowej binarki) wykonuje:

1. **Instaluje `ipmitool`** z repozytorium (gdy jest BMC): `apt-get install --no-install-recommends` (Debian rekomenduje `openipmi`, który dodaje własną usługę), `dnf install` bez słabych zależności, `zypper install --no-recommends`.
2. **Instaluje `smartmontools`** (gdy są dyski i `hardware.smart` nie jest `false`), jeśli nie ma `smartctl`, bez zalecanych pakietów. Pakiet w Debianie włącza `smartd`, który co 30 minut sprawdza dyski i wysyła pocztę do root przy problemach.
3. **Ładuje `ipmi_devintf`**, jeśli interfejs nie jest zarejestrowany, i zapisuje `/etc/modules-load.d/omnibusmcp-ipmi.conf`, aby driver ładował się po restarcie.
4. **Zapisuje drop-in** `/etc/systemd/system/omnibusmcp.service.d/hardware.conf`. Składa go z części, zależnie od sprzętu i przełączników w `config.yaml`. Każda część ma komentarz w pliku:

| Część | Gdy | Zawartość drop-in |
|-------|-----|-------------------|
| IPMI | BMC, `hardware.ipmi` nie jest `false` | `BindPaths=-/dev/ipmi0`, `DeviceAllow=/dev/ipmi0 rw` |
| MegaRAID/PERC | kontroler wykryty, `hardware.smart_sys_admin` nie jest `false` | `BindPaths=-/dev/megaraid_sas_ioctl_node`, `DeviceAllow=/dev/megaraid_sas_ioctl_node rw`, CAP_SYS_ADMIN |
| Dyski bezpośrednie | dyski SATA/SAS na AHCI lub HBA | `PrivateDevices=no`, `DevicePolicy=closed`, `DeviceAllow=block-sd r`, CAP_SYS_RAWIO |
| NVMe | kontrolery NVMe | `DeviceAllow=char-nvme r`; CAP_SYS_ADMIN tylko gdy `hardware.smart_sys_admin` nie jest `false` (log zdrowia); bez niego tylko tożsamość |

Części dyskowe (MegaRAID/PERC, dyski bezpośrednie, NVMe) mogą wymagać capabilities. Dla nich drop-in zawiera linię, która wymienia **cały** zestaw uprawnień usługi (bazowy plus dodatkowe), np.:

```ini
CapabilityBoundingSet=CAP_DAC_READ_SEARCH CAP_SYS_PTRACE CAP_NET_BIND_SERVICE CAP_SYS_ADMIN
```

Cały zestaw jest celowy: wynik nie zależy od tego, czy systemd łączy linie z kilku plików unitów, czy je zastępuje. Osobna linia z samym `CAP_SYS_ADMIN` odebrałaby usłudze `CAP_DAC_READ_SEARCH`, a wtedy moduł pbs nie mógłby czytać klucza API.

Gdy nic nie jest potrzebne (brak BMC i dysków, moduł wyłączony, przełączniki na `false`), install **usuwa** drop-in. Wynik instalacji pokazuje, co drop-in przyznaje, np. `MegaRAID controller + CAP_SYS_ADMIN; disks read-only + CAP_SYS_RAWIO`. Zmiana przełączników w `config.yaml` wymaga ponownego `omnibusmcp install`; install restartuje usługę.

Błędy w tych krokach są ostrzeżeniami: instalacja trwa dalej, a narzędzia podają, czego brakuje.

**Opcje**:
- `--no-packages`: nie instaluje `ipmitool` ani `smartmontools`. Pozostałe kroki (driver, drop-in) są wykonywane. Pakiety trzeba zainstalować ręcznie, a potem zrestartować usługę.

**Uninstall**: usuwa drop-in i plik `modules-load`, ale **nie odinstalowuje `ipmitool` ani `smartmontools`** (mogą być używane przez inne narzędzia).

```bash
# Instalacja z pominięciem pakietów (np. w sieci bez dostępu do repozytoriów)
sudo omnibusmcp install --no-packages
```

## Konfiguracja

Moduł włączany jest przez `modules` (domyślnie `auto`, czyli gdy wykryto BMC lub fizyczne dyski). Sekcja `hardware:` w `/etc/omnibusmcp/config.yaml`:

```yaml
hardware:
  # auto: czytaj BMC, gdy host go ma (domyślnie)
  # false: nigdy nie odpytuj BMC; install usuwa dostęp usługi do /dev/ipmi0
  ipmi: auto
  # auto: czytaj SMART dysków fizycznych (domyślnie)
  # false: nie czytaj SMART; wyłącza też smart_sys_admin
  smart: auto
  # auto: pozwól na CAP_SYS_ADMIN tam, gdzie SMART go wymaga (domyślnie)
  # false: bez CAP_SYS_ADMIN. Dyski za PERC nie są czytane (install ostrzega),
  #        log zdrowia NVMe nie jest czytany (tylko tożsamość)
  smart_sys_admin: auto
```

Każdy przełącznik to `auto` albo `false`; inna wartość powoduje błąd konfiguracji. Po zmianie uruchom `omnibusmcp install`.

Przy jawnej liście modułów (`modules: [linux, hardware]`) moduł `hardware` musi być na liście, inaczej install nie przygotuje dostępu do BMC ani dysków.

## Narzędzia

Wszystkie narzędzia są w Tier 1 (tylko odczyt). Wynik jest ograniczony rozmiarem wyjścia (`limits.max_output_bytes`); przy obcięciu narzędzie dopisuje informację, żeby zawęzić filtry lub obniżyć `limit`.

| Narzędzie | Dostępność | Co zwraca | Parametry |
|-----------|------------|-----------|-----------|
| `hardware_overview` | zawsze | Punkt startowy: producent i model z DMI, numer seryjny, BIOS; BMC (producent, firmware, IPMI, self-test, adres sieciowy, MAC); stan obudowy; pobór mocy; podsumowania czujników, zdarzeń SEL i części FRU; linia pamięci i linia dysków (SMART) | — |
| `hardware_sensors` | z BMC | Czujniki z odczytem, progami i stanem: temperatury, wentylatory, napięcia, prądy, moc (zasilacze i redundancja), sloty dysków, pamięć, procesory, bateria. Najpierw problemy (przekroczone progi lub stan usterki). | `type` (`temperature`, `fan`, `voltage`, `current`, `power`, `drive`, `memory`, `processor`, `battery`, `other`; domyślnie wszystkie), `state` (`all` domyślnie lub `problems`) |
| `hardware_events` | z BMC | Rejestr zdarzeń BMC (SEL), od najnowszego: usterki sprzętowe z ważnością, zasilanie, ECC, progi, dyski, intruzja. Nagłówek podaje zajętość rejestru. | `since` (np. `24h`, `7d`, `30d`), `problems` (tylko usterki, ostrzeżenie lub krytyczne), `limit` (domyślnie 50, max 500) |
| `hardware_disks` | fizyczny host z dyskami, `smartctl` | Tabela wszystkich fizycznych dysków z SMART: problemy na początku; model, numer seryjny, rozmiar, typ, wynik SMART, temperatura, godziny pracy, zużycie SSD, status. Pod tabelą sekcje `Problems` i `Notes`. | `state` (`all` domyślnie lub `problems`: dyski z problemem albo notatką) |
| `hardware_disk` | j.w. | Szczegóły jednego dysku: tożsamość, urządzenie smartctl, status, problemy i notatki, ostatni self-test, tabela atrybutów ATA, log zdrowia NVMe, liczniki SAS, historia self-testów, 5 ostatnich wpisów logu błędów ATA | `disk` (wymagany): ID z `hardware_disks` (kolumna DISK, np. `sda`, `nvme0`, `megaraid,36`) albo numer seryjny |
| `hardware_memory` | moduł aktywny, firmware opisuje sloty pamięci (SMBIOS typu 17) | Podsumowanie pamięci (zainstalowana ilość, sloty, maksymalna pojemność wg firmware, ile widzi system), tabela zajętych slotów, puste sloty, sekcja uwag | — |

Argument `disk` jest sprawdzany względem listy wykrytych dysków; nie da się podać dowolnej ścieżki. Gdy numer `megaraid,N` powtarza się na kilku kontrolerach, ID ma postać `megaraid,N@busH`.

Przykład `hardware_overview` (Dell PowerEdge R740; numer seryjny i adresy zastąpione przykładowymi):

```
Server: Dell Inc. PowerEdge R740, serial number SERIAL001, BIOS 2.21.2 (02/19/2024)
Memory: 128 GB in 8 of 24 slots (8 × 16 GB DDR4 RDIMM 2133 MT/s), error correction multi-bit ECC; details: hardware_memory
BMC: Dell Inc., firmware 7.00, IPMI 2.0, self-test passed
BMC network: static 192.0.2.10/255.255.254.0, gateway 192.0.2.20, MAC 02:00:00:00:00:01, VLAN Disabled
Chassis: power on, power restore policy previous, intrusion inactive, faults: none, last restart cause: chassis power control command
Power draw: 338 W now; over the BMC sampling period average 281 W, min 2 W, max 692 W
Sensors: 134 with a reading; problems: none
Temperatures: Inlet Temp 25 °C, Exhaust Temp 31 °C, highest 46 °C (GPU8 Temp [System Board 1])
Fans: 6 at 9000-9120 RPM
Power supplies: Status [Power Supply 1]: Presence detected; Status [Power Supply 2]: Presence detected
Event log (SEL): 5 entries, 0% used, last added 2026-11-26 10:08:28 CET; faults in the last 24 h: 0 (details: hardware_events)
FRU parts: PS2: PWR SPLY,750W,RDNT,ARTESYN (part 0PJMDNA02); BP1: DRIVE BACKPLANE (part 09WGTDA01); NDC: Intel(R) 10GbE 4P X710 rNDC (part 068M95A01)
```

Na hoście bez BMC linia BMC brzmi `BMC: none detected`. Gdy są dyski, `hardware_overview` dodaje linię `Disks (SMART): <podsumowanie> (details: hardware_disks)`, a przy problemie z odczytem `Disks (SMART): not read: <powód>`.

Linia pamięci stoi zaraz po `Server:`. Gdy są uwagi (np. mieszane moduły), zamiast `details: hardware_memory` pojawia się `N note(s) and details: hardware_memory`. Gdy firmware nie opisuje slotów, linii nie ma. Gdy rekordów SMBIOS nie da się odczytać, linia brzmi `Memory: <powód>`.

Przykład `hardware_events` (Dell PowerEdge R740, 5 wpisów):

```
Event log (SEL): 5 entries, 0% used, overflow false, last added 2026-11-26 10:08:28 CET, last cleared 2026-04-14 08:45:34 CEST

TIME                      SEVERITY   SENSOR                      EVENT                              DETAIL
2026-11-26 10:08:28 CET   recovered  Power Supply Status         Power Supply AC lost (deasserted)  -
2026-11-26 10:05:43 CET   WARN       Power Supply Status         Power Supply AC lost               -
2026-11-26 10:02:38 CET   recovered  Power Supply Status         Power Supply AC lost (deasserted)  -
2026-11-26 10:00:53 CET   WARN       Power Supply Status         Power Supply AC lost               -
2026-04-14 08:45:34 CEST  info       Event Logging Disabled SEL  Log area reset/cleared             -
```

Wpisy o zasilaniu pokazują, że utrata wejścia jednego zasilacza to `WARN`, a jej ustąpienie to `recovered`. Ostatni wiersz (`Log area reset/cleared`) nie ma reguły, więc jest `info`.

Przykład `hardware_sensors` z `type: temperature` (Dell PowerEdge R740, początek tabeli):

```
6 temperature sensors with a reading (6 more without one: absent or disabled hardware)
Problems: none (all within thresholds, no fault states)

SENSOR                         TYPE         READING  STATUS  THRESHOLDS
Temp [Processor 1]             temperature  33 °C    ok      lcr 3, ucr 83
Temp [Processor 2]             temperature  37 °C    ok      lcr 3, ucr 83
Inlet Temp [System Board 1]    temperature  25 °C    ok      lcr -7, lnc 3, unc 42, ucr 47
```

Nazwy czujników, ich liczba i progi zależą od producenta i modelu serwera.

### Dyski: `hardware_disks` i `hardware_disk`

`hardware_disks` otrzymuje nagłówek z liczbą dysków i wersją smartctl, liczbą dysków za kontrolerem MegaRAID/PERC oraz pominiętymi woluminami RAID (to nie są dyski fizyczne). Potem idą sekcje `Problems` i `Notes` (notatki nie zmieniają statusu), a na końcu tabela.

Przykład `hardware_disks` (serwer z PERC i dyskami SATA, skrócone):

```
12 disks (smartctl 7.4), 12 of them behind a MegaRAID/PERC controller
Problems: none
Notes:
  megaraid,3: UDMA CRC errors: 1 (usually a cable, backplane or connector fault, not the disk)
  megaraid,36: UDMA CRC errors: 7 (usually a cable, backplane or connector fault, not the disk); error log entries: 7

DISK         MODEL                       SERIAL     SIZE     TYPE      SMART   TEMP   HOURS  WEAR  STATUS
megaraid,0   SAMSUNG MZ7LM480HMHQ-00005  SERIAL001  480 GB   SSD SATA  PASSED  29 °C  62642  1%    ok
megaraid,2   Samsung SSD 860 QVO 4TB     SERIAL003  4.0 TB   SSD SATA  PASSED  22 °C  62611  6%    ok
megaraid,36  HGST HUH721010ALE600        SERIAL007  10.0 TB  HDD SATA  PASSED  27 °C  62785  -     ok
```

Kolumna `STATUS` to `ok`, `warn`, `crit`, `not read` albo `standby`. `WEAR` to `-`, gdy dysk nie ma pojęcia zużycia (dyski twarde).

Przykład `hardware_disk` (dysk SAS SSD za PERC):

```
Disk megaraid,0: SanDisk LT0800MO, serial SERIAL001, firmware D417, 800 GB, SSD SAS
Device: /dev/bus/4 -d megaraid,0
Status: OK; SMART overall health PASSED; temperature 33 °C (limit 60 °C); power-on hours 55424; endurance used 1%
Last self-test: Background long: Completed at 48248 h
Counters: grown defects 0, uncorrected read/write errors 0

Self-tests (newest first):
  Background long: Completed at 48248 h
  Background short: Completed at 48247 h
```

### Pamięć: `hardware_memory`

`hardware_memory` nie przyjmuje argumentów. Dane pochodzą z tabel SMBIOS firmware'u: rekordy typu 16 (Physical Memory Array) opisują grupy slotów, a rekordy typu 17 (Memory Device) każdy slot. Moduł czyta je z `/sys/firmware/dmi/entries`, więc nie potrzebuje `dmidecode`.

Na wyjściu są:
- **Podsumowanie**: zainstalowana ilość, liczba zajętych slotów z liczbą wszystkich, typ, rozmiar i prędkość modułów oraz korekcja błędów z tablicy pamięci.
- **Maksymalna pojemność** wg firmware'u (gdy podana).
- **Ile widzi system**: `MemTotal` z `/proc/meminfo`. Część pamięci jest zarezerwowana przez firmware i jądro, więc wartość jest niższa niż zainstalowana.
- **Tabela zajętych slotów**: SLOT, BANK (tylko gdy firmware podaje bank), SIZE, TYPE, SPEED, RANK, MANUFACTURER, PART NUMBER, SERIAL NUMBER. SPEED to prędkość skonfigurowana; gdy jest niższa od znamionowej, dopisane jest `(rated X)`.
- **Puste sloty** w jednej linii, np. `Empty slots (16): A5-A12, B5-B12`.
- **Notes** (sekcja uwag, gdy coś wymaga sprawdzenia): moduły różnych rozmiarów, różnych typów (np. RDIMM z LRDIMM), różnych prędkości znamionowych, moduły działające poniżej znamionowej prędkości, różne numery części, system widzi mniej niż 90 % zainstalowanej pamięci (mirroring lub sparing w BIOS albo moduł wyłączony przez firmware).

Gdy BMC jest dostępny, na końcu jest odesłanie do `hardware_events`, gdzie są błędy ECC z rejestru SEL.

Obsługiwane są rozmiary w KB i rozszerzone pole rozmiaru dla modułów od 32 GB. Starsze wersje SMBIOS mają krótsze rekordy; brakujące pola są pomijane. Wypełniacze firmware'u („Not Specified”, „SerNum0”, „Manufacturer0” i podobne) są traktowane jak brak wartości. Sloty z tablic innych niż pamięć systemowa są pomijane.

Producenta podawanego jako kod JEDEC (np. `00AD00B300AD`, `80CE`) moduł zamienia na nazwę dla: Micron, Intel, SK Hynix, Infineon, Samsung, Elpida, Kingston, Corsair, Nanya, A-DATA i Crucial. Nieznane kody i nazwy tekstowe zostają bez zmian.

Przykład `hardware_memory` (wartości przykładowe, numery seryjne zastąpione):

```
Memory: 128 GB in 8 of 24 slots (8 × 16 GB DDR4 RDIMM 2133 MT/s), error correction multi-bit ECC
Maximum capacity (firmware): 768 GB
Seen by the operating system: 125.8 GB (MemTotal; firmware and kernel reserve part of it)

SLOT  SIZE   TYPE        SPEED      RANK  MANUFACTURER  PART NUMBER        SERIAL NUMBER
A1    16 GB  DDR4 RDIMM  2133 MT/s  2     Micron        36ASF2G72PZ-2G1A2  SN0001
A2    16 GB  DDR4 RDIMM  2133 MT/s  2     Micron        36ASF2G72PZ-2G1A2  SN0002
...
B4    16 GB  DDR4 RDIMM  2133 MT/s  2     Micron        36ASF2G72PZ-2G1A2  SN0008

Empty slots (16): A5-A12, B5-B12
```

### Odczyt SMART

Moduł wywołuje `smartctl` tylko w dwóch postaciach:

- `smartctl --scan -j`: lista urządzeń (dyski, także fizyczne dyski za MegaRAID/PERC jako `-d megaraid,N`);
- `smartctl -j -x -n standby [-d TYP] URZĄDZENIE` dla każdego dysku.

Opcja `-n standby` sprawia, że dysk uśpiony nie jest budzony; jest raportowany jako „in standby, not woken up” i ma status OK. Moduł **nigdy nie uruchamia self-testów** i nie zmienia konfiguracji dysków.

Zanim smartctl zostanie wywołany, moduł klasyfikuje każdy dysk `sdX` z listy skanowania na podstawie sysfs (tylko odczyt, bez dodatkowych uprawnień):

- **dysk bezpośredni** (SATA, SAS, także urządzenie nieznanego typu): czytany przez smartctl;
- **wolumin RAID** (np. `/dev/sda` na PERC, sterownik `megaraid_sas`): nie jest dyskiem fizycznym, więc smartctl go nie otwiera. Trafia do sekcji „RAID volumes skipped (not physical disks)” w `hardware_disks`;
- **USB, wymienny lub wirtualny** (pendrive, dysk emulowany przez hypervisor): pomijany bez czytania, bo nie jest dyskiem serwera.

Instalator używa tej samej klasyfikacji, więc decyduje o tym samym zestawie urządzeń. Dzięki temu na serwerze z dyskami NVMe, gdzie usługa widzi `/dev` hosta, woluminy RAID i pendrive nie powodują błędu dostępu.

Dyski za MegaRAID/PERC czytane są przez `-d megaraid,N`. Kontrolery inne niż MegaRAID (HPE Smart Array/cciss, Areca, Adaptec/aacraid) są pomijane z notatką „not supported”; dysków za nimi moduł nie czyta. Na maszynach wirtualnych SMART jest pomijany.

### Ocena zdrowia dysku

Ważność wynika z wyniku SMART każdego dysku. Problemy zmieniają status, notatki nie.

| Stan | Status |
|------|--------|
| SMART FAILED (werdykt ogólny) albo NVMe `critical_warning` różne od 0 | CRIT |
| atrybut ATA „failing now” (wartość na progu lub poniżej) | CRIT |
| dostępny spare NVMe poniżej progu | CRIT |
| reallocated sectors, pending sectors, offline uncorrectable, reported uncorrectable > 0 | WARN |
| atrybut ATA, który kiedyś spadł poniżej progu | WARN |
| SAS: grown defects > 0 albo nieskorygowane błędy odczytu/zapisu > 0; NVMe: media errors > 0 | WARN |
| zużycie ≥ 90 % | WARN |
| temperatura powyżej limitu pracy dysku | WARN |
| ostatni self-test nieudany | WARN |
| dysk nieodczytany (`not read: …`) | WARN |
| dysk w standby | OK („in standby, not woken up”) |

**Notatki** (bez zmiany statusu):
- błędy UDMA CRC (atrybut 199) z podpowiedzią, że to zwykle kabel, backplane lub złącze, a nie dysk;
- wpisy logu błędów ATA;
- wpisy logu błędów NVMe, z adnotacją „often harmless: rejected admin commands”.

**Zużycie (WEAR)** pochodzi z pierwszego dostępnego źródła: `endurance used` (NVMe `percentage_used`), wskaźnik SCSI, statystyka urządzenia ATA „Percentage Used Endurance Indicator”, a na końcu atrybut SSD „life left” (177, 231, 233, 202, 169).

**Kontrola `disks`** (w `health_summary`) zbiera wynik wszystkich dysków: „N disks read, M SMART PASSED; problems: …; notes: …”. Dysk w standby nie jest liczony jako odczytany. Dysk z problemem daje WARN lub CRIT, według tabeli. Gdy moduł nie może odczytać dysków, kontrola podaje przyczynę (zob. [Rozwiązywanie problemów](#rozwiązywanie-problemów)). Przy `hardware.smart: false` kontrola jest OK z powodem.

Przykład fragmentu `health_summary`:

```
[OK     ] hardware/disks: 12 disks read, 12 SMART PASSED; problems: none; notes: megaraid,3 UDMA CRC errors: 1 (usually a cable, backplane or connector fault, not the disk); …
```

## Health checks

`health_summary` zawiera kontrole `hardware/*`:

| Kontrola | Status | Znaczenie |
|----------|--------|-----------|
| `bmc` | OK / **WARN** | BMC odpowiada: producent, firmware, self-test. **WARN**: self-test nie przeszedł, BMC nie odpowiada albo moduł nie może odpytać BMC (z powodem, zob. [Rozwiązywanie problemów](#rozwiązywanie-problemów)). OK, gdy `hardware.ipmi: false`. |
| `sensors` | OK / WARN / **CRIT** | OK: wszystkie czujniki w progach i bez stanów usterki. Gorszy status z problemów (opisy do 5 pozycji). |
| `chassis` | OK / WARN / **CRIT** | Zasilanie i stan obudowy. **CRIT**: główna usterka zasilania lub przeciążenie. **WARN**: usterka sterowania zasilaniem, dysku, chłodzenia albo intruzja obudowy. |
| `events` | OK / **WARN** | Usterki w rejestrze SEL z ostatnich 24 h (najnowsze w opisie) oraz rejestr prawie pełny (≥ 90 %) lub z przepełnieniem. |
| `disks` | OK / WARN / **CRIT** | Stan SMART dysków (zob. [Ocena zdrowia dysku](#ocena-zdrowia-dysku)). **WARN** także, gdy `smartctl` nie jest zainstalowany albo dysków nie da się odczytać z powodu braku uprawnień. OK, gdy `hardware.smart: false`. |

Gdy BMC nie odpowiada, kontrole `sensors`, `chassis` i `events` dostają status UNKNOWN z adnotacją „skipped”.

Pamięć nie ma osobnej kontroli. Błędy ECC są w rejestrze zdarzeń (kontrola `events`), a stan modułów pokazuje `hardware_memory`.

## Klasyfikacja ważności

Ważność wynika z tekstów, które ipmitool podaje dla każdego czujnika i wpisu SEL. Dla dysków zob. [Ocena zdrowia dysku](#ocena-zdrowia-dysku).

**Czujniki progowe** (temperatura, napięcie, prąd, wentylatory):

| Stan | Status |
|------|--------|
| w normie (`ok`) | OK |
| `nc` / `lnc` / `unc` (non-critical) | WARN |
| `cr` / `lcr` / `ucr` (critical) | CRIT |
| `nr` / `lnr` / `unr` (non-recoverable) | CRIT |

**Czujniki dyskretne i wpisy SEL** (stany tekstowe, np. zasilacze, pamięć, dyski):

| Ważność | Przykłady tekstów |
|---------|-------------------|
| CRIT | `Redundancy Lost`, `Non-Redundant: Insufficient Resources`, `Failure detected` (zasilacz), `Drive Fault`, `In Failed Array`, `Uncorrectable`, `IERR`, `Thermal trip`, `Critical overtemperature`, `Fatal`, `BIST failure`, `Hang in POST` |
| WARN | `Redundancy Degraded`, `Non-Redundant`, `Predictive Failure`, `In Critical Array`, `Rebuild`, `AC lost` (jeden zasilacz; wpływ zależy od redundancji), `Out-of-range`, `Config error`, `Correctable` (ECC), `Scrub failed`, `Device Disabled`, `Throttled`, `Intrusion`, `Failure`, `Failed` |
| OK | `Fully Redundant`, `Presence detected`, `Drive Present`, `Connected`, log wyczyszczony i inne teksty bez reguły |

Dodatkowe reguły: czujnik typu „State Asserted” o nazwie zawierającej `FAIL`, `ERR`, `FAULT` lub `PG` (np. „PS1 PG FAIL”) jest WARN w stanie `Asserted`, bo jego stan normalny to `Deasserted`. Bateria w stanie `Low` lub `Failed` jest WARN.

**Wpisy SEL `Deasserted`** (warunek ustąpił) nie są usterką. Gdy tekst wpisu odpowiada usterce, wyświetlany jest jako `recovered`, w przeciwnym razie `info`. Kontrola `events` i `hardware_overview` liczą tylko wpisy `Asserted`.

Czujniki bez odczytu (nieobecne lub wyłączone sloty i moduły) nie są oceniane. Narzędzia podają ich liczbę w nagłówku.

## Wydajność

**BMC (IPMI)**:
- **Cache 30 s**: identyczne wywołania `ipmitool` są współdzielone przez 30 s, więc kolejne wywołania narzędzi i kontroli trwają milisekundy.
- **Jedno wywołanie naraz**: interfejs KCS obsługuje jedno żądanie, więc wywołania `ipmitool` są szeregowane.
- **Kopia SDR**: definicje czujników (SDR) są zapisywane lokalnie na 24 h, co skraca odczyt czujników ok. 3× (na R740: ok. 2,6 s → 0,7 s). Wartości odczytów zawsze pochodzą z BMC.
- **Limity**: 20 s na zwykłe polecenie, 60 s na odczyt SDR, 4 MB wyjścia `ipmitool`.
- **Orientacyjne czasy** (Dell R740): pierwsze `health_summary` ok. 4,3 s, `hardware_overview` ok. 1,1 s.

**Dyski (SMART)**:
- **Cache 5 min**: jeden odczyt wszystkich dysków jest współdzielony przez 5 min. Równoległe wywołania czekają na ten sam odczyt, a odświeża go jedno naraz.
- **Równolegle do 4 dysków**, limit 30 s na dysk, 20 s na skanowanie, 4 MB wyjścia `smartctl` na dysk.
- **Orientacyjne czasy**: odczyt 12 dysków za PERC dodaje ok. 1–2 s do pierwszego `health_summary`; kolejne wywołania z pamięci podręcznej trwają milisekundy.

## Bezpieczeństwo

- **Stałe polecenia odczytu**: moduł wywołuje tylko polecenia wymienione w tabelach wyżej i w [Odczycie SMART](#odczyt-smart). Żadne argumenty od klienta nie trafiają do `ipmitool` ani `smartctl` poza liczbami (`limit`, liczba wpisów SEL) i ścieżką kopii SDR we własnym katalogu. Argument `disk` jest sprawdzany względem wykrytych dysków.
- **Urządzenia z prawem zapisu i capabilities**: drop-in daje usłudze prawo `rw` na `/dev/ipmi0`, a dla MegaRAID/PERC także na `/dev/megaraid_sas_ioctl_node` i CAP_SYS_ADMIN. Przez te urządzenia i tę capability ipmitool albo smartctl mogłyby zmienić BMC lub konfigurację RAID. Moduł wywołuje tylko polecenia odczytu. Przy `hardware.smart_sys_admin: false` CAP_SYS_ADMIN nie jest przyznawany.
- **Dyski bezpośrednie**: `PrivateDevices=no` odsłania `/dev` hosta usłudze, ale `DevicePolicy=closed` i `DeviceAllow` ograniczają dostęp do urządzeń blokowych `sd` (tylko odczyt) i NVMe (tylko odczyt). CAP_SYS_RAWIO jest potrzebne do ATA przez SG_IO.
- **Brak danych logowania**: komunikacja lokalna (in-band) nie wymaga hasła do BMC i nie przechowuje żadnych sekretów.
- **Dane identyfikujące**: `hardware_overview` zwraca numer seryjny (service tag), adres IP i MAC interfejsu BMC. `hardware_disks` i `hardware_disk` zwracają numery seryjne dysków, a `hardware_memory` numery seryjne i części modułów pamięci. Wyniki trafiają do agenta i do dziennika audytu, więc traktuj je jak dane inwentarza.
- **Sandbox**: poza częściami z drop-in usługa nie dostaje capabilities ani innych urządzeń. Zob. [Bezpieczeństwo](../security.md).

## Rozwiązywanie problemów

Kontrola `hardware/bmc` i narzędzia podają przyczynę. Najczęstsze komunikaty:

| Komunikat (skrócony) | Co zrobić |
|----------------------|-----------|
| `IPMI disabled in the configuration (hardware.ipmi: false)` | Zamierzone. Aby włączyć, ustaw `hardware.ipmi: auto`, uruchom `omnibusmcp install` i zrestartuj usługę. |
| `ipmitool is not installed` | `sudo apt install ipmitool` (lub `dnf`/`zypper`), albo `omnibusmcp install`, a potem `sudo systemctl restart omnibusmcp`. |
| `the service has no access to /dev/ipmi0` | Urządzenie istnieje na hoście, ale usługa go nie widzi. Uruchom `sudo omnibusmcp install` (zapisze drop-in) i zrestartuj usługę. Sprawdź, czy istnieje `/etc/systemd/system/omnibusmcp.service.d/hardware.conf`. |
| `no IPMI device: the driver is not loaded` | `sudo modprobe ipmi_devintf`, potem `omnibusmcp install` (zachowa moduł przy starcie). |
| `the BMC does not answer: ...` lub `the BMC did not answer within ...` | BMC zajęte lub niesprawne. Sprawdź ręcznie jako root: `sudo ipmitool mc info` (polecenie tylko do odczytu). Jeśli nie odpowiada, sprawdź `dmesg` pod kątem `ipmi_si`. |
| `cannot open the IPMI device: ...` | Brak dostępu do urządzenia: sprawdź drop-in i uprawnienia. |
| `Note: the log is (nearly) full` | Rejestr SEL jest prawie pełny. Moduł go nie czyści; wyczyść go w BMC (np. w interfejsie iDRAC). |

Komunikaty dotyczące dysków:

| Komunikat (skrócony) | Co zrobić |
|----------------------|-----------|
| `smartctl is not installed` (kontrola `disks`, `Disks (SMART): not read`) | `sudo apt install smartmontools` (lub `dnf`/`zypper`), potem `sudo systemctl restart omnibusmcp`. |
| `SMART disabled in the configuration (hardware.smart: false)` | Zamierzone. Aby włączyć, ustaw `hardware.smart: auto`, uruchom `omnibusmcp install` i zrestartuj usługę. |
| `no physical disks (virtual machine or no SATA/SAS/NVMe disks)` | Zamierzone na maszynach wirtualnych. Na fizycznym serwerze sprawdź, czy dyski są widoczne w systemie. |
| `some disks could not be opened: rerun omnibusmcp install ...` | Odmowa dostępu (`Operation not permitted` lub `permission denied`) do dysku bezpośredniego, któremu instalator przyznaje dostęp, np. dysk dołożony po instalacji. Uruchom `sudo omnibusmcp install` (zapisze drop-in) i zrestartuj usługę. Woluminy RAID i urządzenia USB nie są już otwierane, więc ponowna instalacja nie jest potrzebna z ich powodu. |
| `RAID volumes skipped (not physical disks): sdX` | Zamierzone: `sdX` to wolumin kontrolera RAID (np. PERC), a nie dysk fizyczny. Dyski za kontrolerem są w tabeli `hardware_disks` (`megaraid,N`). |
| `a MegaRAID/PERC controller is present, but the physical disks behind it were not read: ...` | Uruchom `sudo omnibusmcp install` i zrestartuj usługę. Jeśli pisze `hardware.smart_sys_admin: false`, włącz `smart_sys_admin` (CAP_SYS_ADMIN) albo zaakceptuj brak odczytu tych dysków. |
| `NVMe health log not read: it needs CAP_SYS_ADMIN (hardware.smart_sys_admin)` | Zamierzone przy `smart_sys_admin: false` (tylko tożsamość NVMe). Aby czytać log zdrowia, ustaw `auto` i uruchom `omnibusmcp install`. |
| `logical volumes of a ... RAID controller (...): the disks behind it are not supported` | Woluminy kontrolera innego niż MegaRAID są pomijane; dysków za nim moduł nie czyta. |

Komunikaty dotyczące pamięci:

| Sytuacja | Co zrobić |
|----------|-----------|
| brak narzędzia `hardware_memory` na liście | Zamierzone, gdy firmware nie opisuje slotów pamięci (wpisów SMBIOS typu 17), np. na maszynie wirtualnej. Narzędzie wymaga też aktywnego modułu `hardware` (BMC lub fizyczne dyski). |
| linia `Memory: <powód>` w `hardware_overview` | Nie udało się odczytać rekordów SMBIOS. Sprawdź, czy katalog `/sys/firmware/dmi/entries` istnieje i czy usługa go widzi. |
| `Notes` z informacją o części pamięci wyłączonej przez firmware | Sprawdź zdarzenia (`hardware_events`) pod kątem błędów pamięci oraz ustawienia mirroring/sparing w BIOS. Jeśli moduł jest uszkodzony, a firmware nadal go opisuje, narzędzie też go pokaże. |

Ostrzeżenia z instalatora (linia `warning:` w wyjściu `install`):

- `ipmitool not installed (--no-packages)` lub `smartmontools not installed (--no-packages)`: zainstaluj pakiet ręcznie i zrestartuj usługę.
- `... install ipmitool yourself (after apt-get update, ...)`: instalacja pakietu się nie powiodła (często brak indeksu repozytorium). Wykonaj `apt-get update` i zainstaluj pakiet.
- `modprobe ipmi_devintf: ...`: driver nie załadował się. Sprawdź `dmesg`.
- `no IPMI interface registered`: `ipmi_devintf` załadowany, ale BMC nie jest widoczne z systemu. Sprawdź ustawienia BMC/BIOS (interfejs IPMI włączony) i `dmesg`.
- `disks behind the MegaRAID/PERC controller will not be read: they need CAP_SYS_ADMIN (hardware.smart_sys_admin: false)`: zamierzone; zob. przełącznik `smart_sys_admin`.

## Ograniczenia

- **Tylko lokalny BMC (in-band)**. Brak odczytu zdalnego BMC przez sieć (IPMI over LAN) i brak danych z innych serwerów.
- **SMART: przetestowany tylko MegaRAID/PERC**. Dyski SATA/SAS podłączone bezpośrednio (AHCI, HBA) i NVMe nie były testowane na sprzęcie; ścieżka NVMe jest sprawdzona na próbce syntetycznej. Nie ma testów na innych kontrolerach RAID; ich woluminy są pomijane.
- **Dyski za innymi kontrolerami RAID**: HPE Smart Array, Areca, Adaptec nie są obsługiwane (ich dyski nie są czytane).
- **Dyski za PERC wymagają CAP_SYS_ADMIN**: to najmocniejsze uprawnienie w drop-in. Wyłącznik `hardware.smart_sys_admin: false` pozwala je wyłączyć, kosztem braku odczytu dysków za PERC i logu zdrowia NVMe.
- **Brak Tier 2**: moduł nie steruje zasilaniem, BMC, self-testami ani konfiguracją RAID.
- **Czas zdarzeń**: ipmitool drukuje czasy SEL w strefie czasowej hosta. Zły zegar BMC daje złe czasy; moduł go nie koryguje.
- **Przetestowane platformy BMC**: Dell PowerEdge R740 (iDRAC 9) z pełnym zestawem i R720 bez ipmitool. Inni producenci i inne generacje BMC mogą mieć inne teksty czujników; wtedy klasyfikacja może być inna niż opisano.
- **Start usługi**: dostępność narzędzi zapada przy starcie. Po zmianie pakietów albo drop-in zrestartuj usługę.
- **Pamięć: dane z firmware**: `hardware_memory` pokazuje stan z rozruchu, tak jak podał go firmware. Niektóre firmware'y nadal wypisują moduł wyłączony po błędach, a wtedy narzędzie też go pokaże. Moduł nie wykrywa błędów sam; od tego jest `hardware_events`.
- **Pamięć: producenci**: lista nazw producentów (kody JEDEC) jest ograniczona. Inne kody pokazywane są surowo.
- **Pamięć: brak liczników ECC per moduł**: moduł nie czyta liczników błędów EDAC (`/sys/devices/system/edac`). Taka rozbudowa jest możliwa w przyszłości.
