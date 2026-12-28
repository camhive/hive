# Fehlerbehebung

*[English](../troubleshooting.md)*

## Meldungen in der App und was sie bedeuten

Cloud (Konto, Hives, Freigaben):

| Meldung | Ursache | Was tun |
|---|---|---|
| E-Mail oder Passwort falsch / Zu viele Versuche | Zehn fehlgeschlagene Anmeldungen | 15 Minuten warten oder das Passwort zurücksetzen |
| Bitte zuerst die E-Mail bestätigen | Code noch nicht eingegeben | Den Code aus der E-Mail auf der Seite *E-Mail bestätigen* eingeben. Keine E-Mail oder Code abgelaufen: im Spam-Ordner nachsehen, dann auf dieser Seite *Code erneut senden* wählen; der alte Code gilt dann nicht mehr. Seite geschlossen: *Konto erstellen* mit derselben E-Mail-Adresse öffnet sie wieder und sendet einen neuen Code |
| Unbekannter oder abgelaufener Code | Anmeldecode des Hives älter als 10 Minuten, Bestätigungscode der E-Mail älter als 15 Minuten, oder vertippt | `hive claim` erneut ausführen / für die E-Mail auf der Seite *E-Mail bestätigen* *Code erneut senden* wählen |
| Dieser Hive ist bereits zugeordnet | Der Hive gehört zu einem Konto | Dort entfernen, `cloud.json` löschen, Hive neu anmelden (`hive claim`) |
| Das liegt über einer Grenze des Tarifs | Eine Grenze unserer Cloud (Hives, Personen, mit denen Sie teilen, Push-Geräte) | Der Kasten zeigt die Zahl; einen Platz freimachen oder unter *Tarif* nachsehen |
| Etwas langsamer, bitte, auf der Seite eines Hives | Der Hive wurde innerhalb weniger Minuten sehr oft geöffnet: viele Neuladungen, viele Tabs | Die Seite offen lassen: Sie versucht es nach einer Minute von selbst erneut. Nicht benötigte Tabs schließen |
| Der Hive hat nicht geantwortet | Hive offline oder nicht erreichbar | Siehe "Hive offline" unten |
| Der Hive ist bereits entfernt | Aktion an einem widerrufenen Hive | Hive neu anmelden (`hive claim`) |

Hive (Aufnahmen, Kameras, Live):

| Meldung | Ursache | Was tun |
|---|---|---|
| Die Uhr des Hives geht nach | Die Uhrzeit des Computers liegt mehr als eine Minute hinter der Cloud | NTP einschalten: `sudo timedatectl set-ntp true` (ein Raspberry Pi hat keine Uhrenbatterie) |
| Der Hive hat das Zugriffstoken abgelehnt | Der Hive hat die Signaturschlüssel der Cloud nicht erhalten, oder sie haben sich geändert | Den Hive neu starten; im Log nach `keys.set` suchen |
| Das Zugriffstoken ist abgelaufen | Seite lange geöffnet | Neu laden |
| Der Hive hat noch keine gültige Lizenz | Seit dem Anmelden des Hives nie mit der Cloud verbunden | Prüfen, ob er auf der Startseite online ist |
| Der Hive startet noch | Engine oder Speicher nicht bereit | Zehn Sekunden warten; bleibt es so, prüfen, ob MediaMTX installiert ist |
| Die Video-Engine des Hives hat einen Fehler gemeldet | MediaMTX hat eine Kamera oder einen Pfad abgelehnt | `engine/mediamtx.log` im Datenverzeichnis |
| Die Kamera hat nicht geantwortet / hat die Anmeldung abgelehnt | Netzwerk oder Anmeldedaten | Die RTSP-URL mit `ffprobe` von einem anderen Computer prüfen |
| Die Kamera verweist den Hive an eine andere Adresse | Die Kamera hat mit einer Umleitung geantwortet, oft auf HTTPS; der Hive folgt ihr nicht, damit die Anmeldung nirgendwo anders hingeht | Die Umleitung in den Einstellungen der Kamera ausschalten; die Adresse prüfen |
| Die Kamera verlangt ihr Passwort jetzt unverschlüsselt | Sie hat die Anmeldung früher mit Digest angenommen und bietet jetzt nur Basic an; der Hive sendet nichts | Prüfen, ob das Gerät unter der Adresse noch Ihre Kamera ist, dann [wieder auf Digest stellen](cameras.md#eine-kamera-die-ihre-anmeldung-nur-unverschlüsselt-annimmt). Die Anmeldung neu einzugeben sendet das Passwort unverschlüsselt |
| An dieser Adresse antwortet ein anderes Gerät | Die Adresse einer Kamera wurde auf eine geändert, unter der eine andere Kamera oder ein anderes Gerät antwortet | Die IP prüfen; haben Sie die Kamera ersetzt, bestätigen Sie mit *Es ist eine neue Kamera, verwenden* |
| Die Aufnahme ist an dieser Stelle beschädigt | Eine Festplatte, die versagt, ein Stromausfall oder eine auf der Festplatte veränderte Datei: Der Hive kann diese Aufnahme ab hier nicht lesen | Einen späteren Moment wählen, die anderen Aufnahmen sind nicht betroffen. Das Log des Hives nennt die Datei. Kommt es wieder vor, die Festplatte prüfen ([Die Festplatte versagt](#die-festplatte-versagt)) |
| Der Browser kann nicht alle Bilder halten, die er braucht | Die Kamera sendet I-Frames (Keyframes) für ihre Bitrate zu selten | In der Kamera ein [kürzeres I-Frame-Intervall](cameras.md#haupt--und-substream) einstellen; den Moment exportieren, um ihn zu sehen |
| Unerwarteter Fehler (Code) | Etwas, das wir nicht übersetzt haben | Den Code mit Ihrer Meldung senden |

## Hive offline

Auf der Startseite zeigt der Hive einen grauen Punkt.

1. `hive status` auf dem Hive. Wenn gestoppt: `sudo hive start`.
2. `journalctl -u camhive-hive -n 50` (Linux) oder `logs\hive.log` im
   Datenverzeichnis (Windows). Suchen Sie nach `connected` oder dem Grund,
   warum nicht.
3. Ein Hive, der mit einem anderen Datenverzeichnis neu gestartet wurde,
   startet mit einer **neuen Identität** und ist nicht Ihr angemeldeter Hive.
   Stellen Sie sicher, dass der Dienst mit demselben `CAMHIVE_DATA_DIR`
   installiert wurde, mit dem Sie den Hive angemeldet haben.
4. Prüfen Sie die Uhr (`timedatectl`). mTLS scheitert mit einem falschen Datum.
5. Firewall: ausgehend 8443 und 8444 zu `*.camhive.app`.

## Nichts wird abgespielt, Live geht, aber das Archiv nicht

Live und Archiv nehmen verschiedene Wege (siehe [Verbindung](connection.md)).
Wenn Live funktioniert und das Archiv meldet, der Hive habe nicht geantwortet:

- Hive → *Einstellungen* → *Verbindung* → *Details*: Ist das Zertifikat noch *selbstsigniert*? Browser
  lehnen es auf dem Relay-Weg ab. Warten Sie auf das von Let's Encrypt; es
  wird bei jeder Neuverbindung und alle zehn Minuten angefordert.
- Weg "Nicht erreichbar" mit aufgeführten lokalen Adressen: Ihr Router
  blockiert den lokalen Namen. Erlauben Sie `h.camhive.app` in seinen
  DNS-Rebind-Einstellungen.

## Kameras werden nicht gefunden

- Eine Kamera, die funktioniert hat und nach einem Neustart des Routers
  offline ging, hat wahrscheinlich eine neue Adresse bekommen. Im eigenen Netz
  des Hives findet der Hive sie innerhalb von Minuten wieder (siehe
  [Wenn eine Kamera eine neue Adresse bekommt](cameras.md#wenn-eine-kamera-eine-neue-adresse-bekommt));
  sonst tragen Sie ihre neue Adresse unter *Bearbeiten* ein und reservieren
  sie im Router.

- Die Suche nutzt Multicast in Ihrem LAN; Kameras in einem anderen Subnetz
  oder im Gast-WLAN sind für sie unsichtbar. Nutzen Sie die manuelle Adresse.
- Bei vielen Kameras muss ONVIF erst in den Kameraeinstellungen eingeschaltet
  werden, manchmal mit einem eigenen ONVIF-Benutzer.
- RTSP-Pfade unterscheiden sich je nach Hersteller; siehe die Tabelle unter
  [Kameras](cameras.md).

## Eine Kamera ist offline

Öffnen Sie die Kamera oder sehen Sie in die Liste: Die App sagt, warum der
letzte Verbindungsversuch des Hives gescheitert ist und was zu tun ist. Alle
Gründe stehen unter
[Warum eine Kamera offline ist](cameras.md#warum-eine-kamera-offline-ist). Sind alle
im selben Moment offline gegangen, sehen Sie zuerst nach dem Hive: `hive status` auf
seinem Computer sagt, ob seine Video-Engine hängt
([mehr](#die-video-engine-wurde-von-selbst-neu-gestartet)).

## Die Personenerkennung pausiert oder zeigt nichts

Die Gründe einer Pause und was bei jedem zu tun ist, stehen unter
[Wenn die Erkennung pausiert](person-detection.md#wenn-die-erkennung-pausiert).
Zeigt die App gar nichts von Personen, siehe
[Die App zeigt nichts von Personen](person-detection.md#die-app-zeigt-nichts-von-personen).

## Port beim Start schon belegt

`listen tcp 127.0.0.1:16016: bind: address already in use` bedeutet, dass ein
anderer Hive-Prozess läuft, typischerweise ein `hive run` im Vordergrund neben
dem Dienst. Beenden Sie einen davon.

`port 9997/tcp is not free` (oder 8889/tcp, 8890/udp) im Log des Hives und in
`hive status` betrifft seine Video-Engine: siehe
[Aufnahme gestoppt](#aufnahme-gestoppt).

## Aufnahme gestoppt

Der Hive prüft einmal pro Minute, ob er aufnimmt: ob der Ordner, in den er
aufnimmt, da ist, auf derselben Festplatte wie beim Start liegt und einen
kleinen Schreibvorgang annimmt; ob seine Datenbank ohne Festplattenfehler
antwortet; ob seine Video-Engine läuft; und, solange eine Kamera online ist, ob innerhalb von
`recording_stall_minutes` (Standard 10) plus einer Segmentlänge eine neue
Aufnahme begonnen hat. Eine fehlende, gewechselte oder nicht eingebundene
Festplatte zählt sofort; ein fehlgeschlagener Schreibvorgang, Datenbankfehler,
eine fehlende Video-Engine und ein Stillstand erst, wenn auch die nächste Prüfung sie findet. Schlägt
eines davon fehl, bekommt der Eigentümer sofort eine Benachrichtigung (Gruppe
„Speicher“, nie in einer Zusammenfassung; ein weiterer Stopp innerhalb von 15
Minuten nach dem letzten wird gemeldet, wenn diese vorbei sind, außer der
Hive nimmt bis dahin wieder auf), die
App zeigt einen roten Hinweis **Aufnahme gestoppt am <Zeit>: <Grund>** auf der
Hive-Seite und über den Aufnahmen einer Kamera, und `hive status` schreibt
`NOT RECORDING since …`. Der Hive meldet das der Cloud direkt, ohne seine
Festplatte, und wiederholt es, bis die Cloud es bestätigt; erreicht die App
den Hive nicht, zeigt sie, was der Hive zuletzt gemeldet hat. Nimmt er wieder
auf, bekommt der Eigentümer „nimmt wieder auf“ auf denselben Wegen.

| Grund | Was passiert ist | Was zu tun ist |
|---|---|---|
| die Festplatte ist nicht eingebunden | der Einhängepunkt der Festplatte (aus `/etc/fstab`) ist ein leerer Ordner auf der Systemfestplatte: die Festplatte fehlte beim Start | Festplatte anschließen, `sudo mount -a`, Hive neu starten |
| der Ordner ist weg | die Festplatte wurde abgezogen oder ihre Einbindung ging verloren (eine USB-Festplatte, die wegfiel) | Festplatte anschließen, einbinden (`sudo mount -a` mit der fstab-Zeile aus [Eine externe Festplatte](install-hive.md#eine-externe-festplatte-über-fstab-einbinden-per-uuid)), Hive neu starten |
| auf einer anderen Festplatte | die Festplatte wurde als neues Gerät wieder eingebunden, oder der Ordner liegt jetzt auf der Systemfestplatte | Hive neu starten (`sudo hive restart`) |
| kann nicht schreiben | die Festplatte ist voll, nach Fehlern nur noch lesbar, oder die Rechte des Ordners haben sich geändert | siehe [Die Festplatte versagt](#die-festplatte-versagt) und `hive status` |
| Datenbankfehler | `hive.db` antwortet mit E/A- oder Beschädigungsfehlern | Hive neu starten; bleibt es, versagt die Festplatte |
| seine Video-Engine läuft nicht, antwortet nicht oder nimmt keine Kamera an, und `hive status` sagt **does not answer** oder **takes no camera** | die Video-Engine hängt, und drei Neustarts innerhalb einer Stunde haben nicht geholfen. Dann sind alle Kameras offline; an ihnen liegt es nicht | den Computer des Hives neu starten; kommt es wieder, siehe [Die Festplatte versagt](#die-festplatte-versagt). Siehe [Die Video-Engine wurde von selbst neu gestartet](#die-video-engine-wurde-von-selbst-neu-gestartet) |
| seine Video-Engine läuft nicht, antwortet nicht oder nimmt keine Kamera an, und `hive status` sagt etwas anderes | ein anderes Programm belegt einen Port der Engine, ein zweiter Hive läuft mit denselben Daten, oder die Engine endet oder hängt beim Start; `hive status` sagt, was es ist | dieses Programm oder den zweiten Hive beenden: Der Hive versucht es weiter, zwei Sekunden nach jedem fehlgeschlagenen Start. Oder der Engine in `hive.yaml` andere Ports geben (`engine_api_port`, `engine_webrtc_port`, `engine_webrtc_udp_port`) und den Hive neu starten. Ist es ein `mediamtx`, das ein früherer Lauf des Hives zurückgelassen hat, beendet ein Hive unter Linux es von selbst und schreibt das ins Aktivitätsprotokoll; unter Windows beenden Sie es im Task-Manager |
| keine neue Aufnahme | Kameras sind online, aber die Video-Engine schreibt nichts | `hive diag`, dann Hive neu starten |

Die Aufnahmen vor dem Stopp bleiben auf der Festplatte; der Hive vergisst sie
nicht, weil die Festplatte eine Weile fehlte. Die Kehrseite: Leeren Sie den
Archivordner von Hand, oder formatieren Sie die Festplatte und binden sie ohne
`hive move-data` wieder ein, zeigt die App die alten Aufnahmen weiter an (sie
lassen sich nicht mehr abspielen), bis eine Kamera die erste neue schreibt;
das Log des Hives meldet bis dahin jede Minute
`archive reconcile … holds no segment`.

## Der Hive wurde von selbst neu gestartet

Ein Hive kann hängen: Sein Prozess ist da, aber er antwortet nicht mehr, oder ein
Teil von ihm steht still. `hive-updater`, der den Hive startet, fragt ihn jede
halbe Minute und startet ihn neu, wenn er eine Weile stillsteht: nach etwa zwei
Minuten ohne Antwort, nach etwa sieben, wenn nur ein Teil stillsteht. Sie müssen
nichts tun; dazwischen nimmt der Hive womöglich nichts auf. Während er seine Daten auf
eine andere Festplatte verschiebt, Aufnahmen exportiert oder verschlüsselt,
bekommt er mehr Zeit.

Sie sehen es als **Der Hive stand still und wurde neu gestartet** in der
Aktivität des Hives und in `hive status`:

```
restarted by hive-updater 2026-12-27 03:12 +01:00: the hive had not answered for 2m10s
```

Nach drei solchen Neustarts in einer Stunde lässt der Updater den Hive für den
Rest dieser Stunde in Ruhe (**Der Hive steht immer wieder still; vorerst kein
weiterer Neustart**). Starten Sie ihn dann selbst neu (`sudo hive restart`),
sehen Sie nach der Festplatte ([Die Festplatte versagt](#die-festplatte-versagt))
und melden Sie das Problem. Unter Linux steht in der Datei `goroutines.last.txt`
im Log-Verzeichnis des Hives, was er gerade tat: Namen von Funktionen und Zahlen.
Dieselbe Datei schreibt der Hive, wenn er abstürzt; dann beginnt sie mit dem
Fehler, der zitieren kann, woran der Hive gerade arbeitete. Sehen Sie sich die
ersten Zeilen an, bevor Sie sie weitergeben. Sie ist nicht im Diagnosepaket,
hängen Sie sie also selbst an.

Dafür muss einmal das Paket einer Version nach v0.1.13 installiert werden;
automatische Updates allein bringen es nicht
([Aktualisieren](install-hive.md#aktualisieren)).

## Die Video-Engine wurde von selbst neu gestartet

Der Hive nimmt mit einem zweiten Programm auf, seiner Video-Engine. Er fragt sie alle
10 Sekunden, ob sie noch arbeitet, und startet sie neu, wenn sie etwa eine Minute lang
nicht geantwortet hat. Dabei sind alle Kameras bis zu einer Minute lang zugleich
offline, und von ihren Aufnahmen fehlen etwa anderthalb Minuten. Sie müssen nichts tun,
und Router und Kameras müssen Sie nicht prüfen.

Er startet auch eine Engine neu, die zwar antwortet, aber fünf Minuten lang das Video
keiner Kamera annimmt, obwohl die Kameras es senden. Kameras, die ausgeschaltet oder nicht
erreichbar sind oder ihr Passwort ablehnen, sind nie ein Grund dafür.

Sie sehen es als **Die Video-Engine antwortete nicht und wurde neu gestartet** oder **Die
Video-Engine nahm keine Kamera an und wurde neu gestartet** in der Aktivität des Hives und
in `hive status`:

```
video engine restarted by the hive 2026-12-27 10:12 +01:00: it had not answered for 1m0s
```

Nimmt die Engine eine einzelne Kamera nicht an, während sie andere aufnimmt, wird sie
nicht neu gestartet, denn das würde alle unterbrechen. Diese Kamera ist dann offline mit
dem Grund *Der Hive kann das Video der Kamera gerade nicht annehmen*, und der Hive versucht
es von selbst weiter. Bleibt es so, sehen Sie nach der Festplatte.

Einmal ist kein Grund zur Sorge. Nach drei solchen Neustarts in einer Stunde lässt der
Hive die Engine für den Rest dieser Stunde in Ruhe und meldet, dass
[die Aufnahme gestoppt ist](#aufnahme-gestoppt). Starten Sie dann den Computer des
Hives neu, sehen Sie nach der Festplatte ([Die Festplatte
versagt](#die-festplatte-versagt)) und melden Sie das Problem mit `hive diag`.

## Die Festplatte versagt

Der Hive prüft die Festplatte, auf die er aufnimmt, beim Start und alle 30
Minuten. Er liest SMART mit `smartctl` (installieren Sie `smartmontools`; ein
USB-Gehäuse wird erneut als SAT gefragt), die I/O-Fehler des Kernels auf
dieser Festplatte (`journalctl -k`, sonst `dmesg`), seine eigenen und die
fehlgeschlagenen Schreibvorgänge der Video-Engine und ein kleines
Testschreiben. Ausstehende oder nicht korrigierbare Sektoren, 50 oder mehr
umgelagerte Sektoren, eine fehlgeschlagene SMART-Prüfung, eine NVMe-SSD über
ihrer Nennhaltbarkeit, I/O-Fehler des Kernels oder fehlgeschlagene
Schreibvorgänge bedeuten **versagt**: Der Hive nimmt weiter auf, der
Eigentümer erhält eine Benachrichtigung (Gruppe „Speicher“) und auf der
Hive-Seite einen Hinweis mit dem, was der Hive gesehen hat. Schlägt das
Testschreiben fehl, weil die Festplatte nicht beschreibbar ist (ein I/O-Fehler
oder ein schreibgeschützt neu eingebundenes Dateisystem), ist der Zustand
**ausgefallen**: Die Aufnahme ist gestoppt. Eine volle Festplatte versagt
nicht; das ist *wenig Speicher*.

Was zu tun ist: Sichern Sie `hive.key`, `cloud.json`, `hive.yaml`,
`archive-key/` und `hive.db` aus dem Datenverzeichnis (der Hinweis nennt sie
mit vollem Pfad) und ersetzen Sie die Festplatte mit
`sudo hive move-data <neues-verzeichnis>` wie unter
[Die Festplatte ersetzen](install-hive.md#die-festplatte-ersetzen). Die
Benachrichtigung endet, wenn die Festplatte einen Tag lang gesund aussah, oder
bei der ersten Prüfung mit gesundem SMART-Bericht und gelungenem
Testschreibvorgang, wenn nur Kernel-Fehler sie ausgelöst hatten und keine neuen
kamen (eine Festplatte, die nach einem Ausfall wieder eingebunden wurde). Eine
ausgefallene Festplatte stoppt auch die Aufnahme: siehe
[Aufnahme gestoppt](#aufnahme-gestoppt).

Ohne `smartctl` und ohne Zugriff auf das Kernel-Protokoll ist der Zustand
*unbekannt*, ebenso auf Dateisystemen, deren Festplatte der Hive nicht
ermitteln kann (btrfs-Subvolumes, ZFS, mergerfs, Netzlaufwerke); unter
Windows und macOS ist er unbekannt, solange die eigenen Schreibvorgänge des
Hives nicht fehlschlagen. Eine Festplatte, die bei einer Prüfung schläft,
wird nicht geweckt; sie wird bei der nächsten wieder gefragt.

## Logs

| Was | Wo |
|---|---|
| Hive | `<data>/logs/hive.log` (JSON-Zeilen, 20 MB × 5) und das Dienstjournal |
| Video-Engine | `<data>/engine/mediamtx.log` (bei jedem Start der Engine neu; das vorige heißt `mediamtx.log.1`) |
| Dienstjournal (Linux) | `journalctl -u camhive-hive -f` |

Passwörter in Kamera-URLs werden in Logs unkenntlich gemacht.

## Das Diagnosepaket

```bash
sudo hive diag
```

schreibt `camhive-diag-<timestamp>.zip` in das Datenverzeichnis und listet
seinen Inhalt: Versionen, die Konfiguration mit maskierten Geheimnissen,
Kameras ohne Passwörter, Speicherbelegung, letzte Aktionen und Löschungen und
die Logs. Es enthält kein Video, keine Schlüssel und keine Passwörter. Lesen
Sie es durch und hängen Sie es dann an Ihre Meldung an. Der Support kann den
Hive auch über die Cloud um ein Paket bitten; es landet am selben Ort und wird
unter *Aktivität* vermerkt.
