# Kameras

*[English](../cameras.md)*

Öffnen Sie einen Hive: Seine Seite zeigt alle Kameras. Nur der Besitzer kann
Kameras hinzufügen, bearbeiten, ausschalten oder entfernen; Mitglieder sehen
die Kameras, die für sie freigegeben sind. *Kamera hinzufügen* ist die letzte
Kachel (oder die letzte Zeile der Liste). Bearbeiten, Ausschalten und Entfernen
finden Sie an der geöffneten Kamera und in der Liste.

## Kamera über ONVIF hinzufügen (empfohlen)

1. *Kamera hinzufügen* → *Im Netz suchen (ONVIF)*. Der Hive durchsucht Ihr Netz
   einige Sekunden lang und listet die Geräte, die geantwortet haben.
2. Wählen Sie ein Gerät oder tippen Sie seine Dienstadresse von Hand ein
   (üblich ist `http://192.168.1.50/onvif/device_service`). Geben Sie
   Benutzername und Passwort der Kamera ein und drücken Sie *Profile lesen*.
3. Der Hive liest Hersteller, Modell und Firmware und listet die Profile der
   Kamera. Das größte Profil ist als **Hauptstream** vorausgewählt, das
   kleinste als **Substream**. Geben Sie der Kamera einen Namen und optional
   eine Gruppe und speichern Sie.

Kameras mit falscher Anmeldung antworten "Die Kamera hat die Anmeldung
abgelehnt". Kameras in einem anderen VLAN oder hinter einer WLAN-Isolierung
findet die Suche nicht; nutzen Sie dann die manuelle Adresse oder das
RTSP-Formular.

Der Hive sendet die Anmeldung der Kamera nur an die Adresse, die Sie gewählt
haben, auch wenn das Gerät für sich oder sein Video eine andere nennt:

- "Die Kamera verweist den Hive an eine andere Adresse" heißt, dass sie mit
  einer Umleitung geantwortet hat. Oft will sie auf HTTPS umleiten: Schalten Sie
  das in den Einstellungen der Kamera aus. Prüfen Sie sonst die Adresse. Eine
  Kamera, die das nur für ihr Video tut, wird hinzugefügt und bleibt offline,
  [mit demselben Satz](#warum-eine-kamera-offline-ist).
- Ein Gerät, das nur das Video einer Kamera an anderer Stelle weiterreicht,
  zeigt deren Profile, aber die Kamera bleibt offline. Fügen Sie diese Kamera
  stattdessen [über ihre RTSP-Adresse](#kamera-über-rtsp-adresse-hinzufügen)
  hinzu.

## Kamera über RTSP-Adresse hinzufügen

Nutzen Sie das für Kameras ohne ONVIF oder wenn die Suche sie nicht sieht.

| Feld | Bedeutung |
|---|---|
| Name | Pflichtfeld, bis zu 100 Zeichen |
| Gruppe | Optionale Bezeichnung zum Sortieren der Liste |
| RTSP-URL | Der **Hauptstream**, `rtsp://host:554/path`. Schreiben Sie die Anmeldedaten nicht in die URL |
| Substream-URL | Optional: der zweite, kleinere Stream der Kamera (`rtsp://` oder `rtsps://`, ohne Anmeldedaten in der URL); es gilt dieselbe Anmeldung |
| Kamera-Benutzer, Kamera-Passwort | Die Anmeldung der Kamera; der Hive speichert das Passwort verschlüsselt |

Den Pfad finden Sie im Handbuch der Kamera oder auf der Support-Seite des
Herstellers. Häufige Pfade:

| Kamera | Haupt | Sub |
|---|---|---|
| Sonoff CAM-S2 | `rtsp://IP:554/av_stream/ch0` | `rtsp://IP:554/av_stream/ch1` |
| Reolink | `rtsp://IP:554/h264Preview_01_main` | `…_sub` |
| Hikvision / HiLook | `rtsp://IP:554/Streaming/Channels/101` | `…/102` |
| Dahua / Amcrest | `rtsp://IP:554/cam/realmonitor?channel=1&subtype=0` | `subtype=1` |
| TP-Link Tapo | `rtsp://IP:554/stream1` | `stream2` |

Eine schnelle Prüfung von jedem Computer, auf dem ffmpeg installiert ist:

```bash
ffprobe -rtsp_transport tcp "rtsp://user:pass@192.168.1.50:554/av_stream/ch0"
```

Tragen Sie den Substream ein, wenn die Kamera einen hat (Spalte Sub der Tabelle
oben): Raster und Fernzugriff nutzen ihn dann statt des vollen Streams. Sie
können ihn später unter **Bearbeiten** hinzufügen, ändern oder entfernen; ein
leeres Feld entfernt ihn. Hives älter als v0.1.8 übernehmen den Substream nur
beim Hinzufügen der Kamera; zum Bearbeiten braucht es v0.1.8.

## Haupt- und Substream

Jede Kamera hat einen **Hauptstream** (volle Qualität) und kann einen
**Substream** haben (reduziert). Beide werden aufgezeichnet. Die App nutzt den
Substream für mittlere und kleine Kacheln; hat eine Kamera nur einen Stream,
nutzt die App diesen.

Wenn Sie ohnehin in den Einstellungen der Kamera sind: Stellen Sie das
**I-Frame-Intervall des Substreams** (auch *Keyframe-Intervall* oder *GOP*) auf
höchstens 2 Sekunden, also auf das Doppelte der Bildrate, wo es in Bildern
gezählt wird, und schalten Sie *intelligente Codecs* wie H.264+ oder H.265+
aus. Die Personenerkennung
[braucht das](#personenerkennung-und-das-video-der-kamera).

Geben Sie auch dem **Hauptstream** ein I-Frame-Intervall: 2 bis 4 Sekunden sind
gut, 10 sind in Ordnung. Um einen Moment einer Aufnahme zu zeigen, braucht die
App jedes Bild seit dem letzten I-Frame davor. Bei langen Intervallen dauert
jeder Sprung auf der Zeitleiste länger, und wenn diese Bilder zusammen mehr als
etwa 150 MB groß sind (bei 8 Mbit/s zweieinhalb Minuten, bei 50 Mbit/s 24
Sekunden), nimmt Chrome sie nicht an und die App meldet, dass die Keyframes zu
weit auseinander liegen. Verloren ist nichts: Ein
[Export](live-and-archive.md#export) dieses Moments funktioniert.

## Einschalten, bearbeiten, entfernen

- **Aktiv** (*Ausschalten* / *Einschalten* an der geöffneten Kamera) heißt,
  dass der Hive die Kamera abruft und aufzeichnet. Schalten Sie sie aus, um die
  Aufnahme zu stoppen und die Kamera samt Verlauf zu behalten. Ausgeschaltete
  Kameras bleiben für den Besitzer sichtbar, damit er sie wieder einschalten
  kann.
- **Bearbeiten** ändert Name, Gruppe, Anmeldung, Adresse und bei RTSP-Kameras
  die Substream-URL. Lassen Sie das Passwort leer, um das aktuelle zu
  behalten. Eine neue Adresse (IP oder Hostname) behält die Kamera, ihre
  Aufnahmen und ihre Freigaben; Ports und Pfade bleiben. Antwortet dort ein
  anderes Gerät, meldet der Hive das und verschiebt die Kamera nur, wenn Sie
  bestätigen, dass es eine neue Kamera ist (dann lernt er das neue Gerät).
- **Entfernen** löscht die Kamera aus dem Hive. Ihre Aufnahmen bleiben auf der
  Festplatte, bis die Aufbewahrung sie entfernt, und zwar nach der Einstellung
  des ganzen Hives: Die eigene Aufbewahrung einer Kamera verschwindet mit der
  Kamera.

## Wenn eine Kamera eine neue Adresse bekommt

Router zu Hause vergeben Adressen, die sich ändern können, etwa nach einem
Stromausfall. Der Hive merkt sich, was jede Kamera ist: ihre Netzwerkkarte
(MAC) und bei ONVIF-Kameras ihre Geräte-ID und Seriennummer. Ist eine Kamera im
eigenen Netz des Hives zwei Minuten lang offline, sucht der Hive nach ihr: Er
bittet ONVIF-Kameras, sich zu melden, und spricht still jede Adresse seines
Netzes an (höchstens 254), um zu sehen, welches Gerät welche MAC hat. Danach
sucht er nach 2, 5 und 15 Minuten erneut und stündlich, solange die Kamera
fehlt.

Er verschiebt die Kamera nur, wenn das gefundene Gerät zu allem passt, was er
weiß, und die Anmeldung der Kamera annimmt. Die Anmeldung wird nur an ein Gerät
gesendet, dessen MAC oder Geräte-ID bereits passt, und nur als Digest, nie im
Klartext. Die Kamera behält ihre ID, Aufnahmen und Freigaben; die Zeitleiste
zeigt ein Ereignis *Kameraadresse geändert* (`camera.address_changed`).

Das Bearbeitungsformular der Kamera zeigt, was der Hive über sie weiß und ob
er sie auf diese Weise finden kann:

- *Bekommt die Kamera vom Router eine neue Adresse, findet der Hive sie
  wieder.* — Sie ist im Netz des Hives.
- *Diese Kamera ist in einem anderen Netz als der Hive* — hinter einem Router
  oder in einem anderen VLAN. Dort kann der Hive nicht suchen; reservieren Sie
  die Adresse der Kamera in Ihrem Router und ändern Sie sie von Hand, wenn sie
  wechselt.

Adressen für Kameras im Router zu reservieren (DHCP-Reservierung, "immer
diese IP zuweisen") ist in jedem Fall die zuverlässigste Einrichtung. Kameras,
die vor dieser Version hinzugefügt wurden, lernen ihre Identität bei ihrer
nächsten Verbindung; bis dahin lässt sich ein Umzug nicht automatisch beheben.
Zwei gleiche RTSP-Kameras hinter einem WLAN-Repeater, der MAC-Adressen
umschreibt, lassen sich nicht unterscheiden; ändern Sie ihre Adresse von Hand.

## Status

Kacheln und Liste zeigen den Online-Status jeder Kamera, alle 10 Sekunden
aktualisiert. Eine Kamera ist online, wenn ihr Hauptstream Daten liefert; zwei
fehlgeschlagene Prüfungen hintereinander (etwa 10 Sekunden) markieren sie als
offline. Änderungen werden als Ereignisse festgehalten, sichtbar als Marken auf
der Zeitleiste des Archivs und unter *Aktivität*.

### Warum eine Kamera offline ist

Der Hive versucht es bei einer Kamera, die offline ist, immer wieder: Nach
einem gescheiterten Versuch wartet er höchstens eine halbe Minute. Die geöffnete
Kamera und die Liste sagen, warum der letzte Versuch gescheitert ist, wann er
war und was zu tun ist; eine Kachel nennt nur den Grund. Personen, mit denen die
Kamera geteilt ist, werden stattdessen an den Besitzer verwiesen.

| Die App sagt | Was der Hive gesehen hat | Was zu tun ist |
|---|---|---|
| Die Kamera antwortet nicht unter ihrer Adresse | Keine Verbindung: keine Antwort in der Zeit, abgewiesen oder kein Weg dorthin | Prüfen Sie Strom und Netzwerk der Kamera und ihre Adresse. Bei einer Kamera in einem anderen Netz muss ein Router oder eine Firewall dazwischen den Hive zu ihr durchlassen: Dass Ihr Laptop sie erreicht, heißt nicht, dass der Hive es kann |
| Die Kamera lehnt die Anmeldung ab | Die Kamera hat geantwortet, dass die Anmeldung falsch ist, fehlt oder den Stream nicht sehen darf | Geben Sie die Anmeldung unter *Kamera bearbeiten* neu ein. Manche Kameras sperren eine Anmeldung nach vielen falschen Versuchen für eine Weile |
| Die Kamera verlangt ihr Passwort jetzt unverschlüsselt, was sie früher nicht getan hat | Die Kamera hat die Anmeldung früher verschlüsselt (Digest) angenommen und will sie jetzt nur noch als lesbaren Text (Basic). Der Hive sendet sie nicht | Prüfen Sie, ob das Gerät unter dieser Adresse noch Ihre Kamera ist. Wenn ja, [stellen Sie sie wieder auf Digest](#eine-kamera-die-ihre-anmeldung-nur-unverschlüsselt-annimmt) |
| Die Kamera hat diesen Stream nicht | Die Kamera hat geantwortet, dass unter dem Pfad des Streams nichts ist | Prüfen Sie die Stream-URL in den Einstellungen der Kamera; hat sie sich geändert, fügen Sie die Kamera mit der neuen erneut hinzu |
| Die Kamera verweist den Hive an eine andere Adresse | Die Kamera hat geantwortet, dass ihr Video unter einer anderen Adresse liegt. Der Hive geht nicht dorthin, damit die Anmeldung der Kamera nirgendwo anders hingeht; ein anderer Port oder Pfad der Kamera selbst ist in Ordnung | Kommt das Video von einem anderen Gerät, etwa einem Rekorder, fügen Sie die Kamera mit dessen Adresse hinzu. Prüfen Sie sonst den Stream in den Einstellungen der Kamera |
| Der Hive erreicht die Kamera, bekommt aber kein Video | Die Kamera hat die Verbindung angenommen und dann nicht geantwortet oder innerhalb von 20 Sekunden kein Bild geschickt | Starten Sie die Kamera neu und prüfen Sie in ihren Einstellungen, ob der Stream eingeschaltet ist |
| Der Hive kann das Video der Kamera gerade nicht annehmen | Die Video-Engine des Hives läuft nicht oder nimmt den Stream nicht an | Das liegt nicht an der Kamera. Bleibt es so, siehe [Aufnahme gestoppt](troubleshooting.md#aufnahme-gestoppt), und starten Sie den Hive neu |
| Der Hive konnte den Grund nicht feststellen | Alles andere; der Hive rät nicht | Im Log des Hives steht, was die Kamera geantwortet hat |

Eine Kamera in einem anderen Netz als der Hive sucht der Hive nicht, wenn sich
ihre Adresse ändert (siehe oben); die App erinnert den Besitzer daran, solange
die Kamera nicht antwortet oder der Grund nicht bekannt ist.

Eine Kamera, die den Hive für ihr Video an ein anderes Gerät verweist, wurde von
einem Hive vor v0.1.13 aufgenommen. Ab v0.1.13 endet die Aufnahme, und die App
zeigt den Satz oben. Damit sie wieder aufgenommen wird, fügen Sie sie
[über ihre RTSP-Adresse](#kamera-über-rtsp-adresse-hinzufügen) hinzu: mit der
Adresse des Geräts, das das Video hat, und dessen Anmeldung. Die vorhandenen
Aufnahmen bleiben beim alten Eintrag.

Bei einer Kamera, die gerade erst weggefallen ist, kann einige Sekunden
lang „konnte den Grund nicht feststellen“ stehen, bis zum nächsten Versuch. Die
Sätze gelten dem Hauptstream. Sie brauchen einen Hive ab v0.1.13; bei einem
älteren sagt die App nur *Kamera offline*.

### Eine Kamera, die ihre Anmeldung nur unverschlüsselt annimmt

Kameras nehmen ihre Anmeldung auf eine von zwei Arten an: mit **Digest**, wobei
das Passwort selbst nie über das Netz geht, oder mit **Basic**, wobei jedes Gerät
es lesen kann, das den Datenverkehr mitliest. Der Hive verwendet Digest, sobald
die Kamera eine Form davon anbietet, die er kennt; sonst bleibt nur Basic.

- **Die App sagt, dass die Kamera ihre Anmeldung nur unverschlüsselt annimmt.**
  Die Kamera bietet Basic an und kein Digest, das der Hive kennt. Sie wird wie gewohnt aufgenommen; den Hinweis
  sieht nur der Besitzer. Suchen Sie in den Einstellungen der Kamera nach
  *RTSP-Authentifizierung* und wählen Sie *Digest*. Gibt es diese Einstellung
  nicht, geben Sie der Kamera ein Passwort, das Sie nirgendwo anders verwenden.
- **Die App sagt, dass die Kamera ihr Passwort jetzt unverschlüsselt verlangt.**
  Die Kamera hat früher Digest verwendet, und der Hive merkt sich das, auch über
  einen Neustart hinweg. Vielleicht hat jemand die Einstellung geändert, oder die
  Kamera wurde zurückgesetzt, oder ein anderes Gerät antwortet unter ihrer
  Adresse und will das Passwort haben. Deshalb sendet der Hive nichts und nimmt
  nicht auf. Prüfen Sie zuerst das Gerät; stellen Sie es dann auf Digest, und der
  Hive verbindet sich von selbst.

Kann Ihre Kamera kein Digest oder kein Digest mehr, hilft nur, ihre Anmeldung
unter *Kamera bearbeiten* neu einzugeben. Der Hive vergisst dann, dass die Kamera
je Digest verwendet hat, und sendet das Passwort unverschlüsselt. Dasselbe geschieht, wenn Sie eine neue
Adresse eintragen. Tun Sie das also nur, wenn Sie sicher sind, dass das Gerät
Ihre Kamera ist.

Beides braucht einen Hive ab v0.1.13. Wie eine Kamera ihre Anmeldung annimmt,
lernt der Hive bei der ersten Verbindung nach diesem Update.

## Kamerazustand

Der Hive beobachtet auch, wie es jeder Kamera geht, damit Sie von einem
defekten Kabel oder einer ausgefallenen Beleuchtung erfahren, bevor Aufnahmen
fehlen. Trifft ein Grund zu, zeigt die Kameraseite eine Zustandszeile mit dem,
was der Hive gemessen hat, und einem Rat, und die Kamera bekommt ein kleines
Zeichen in der Liste und auf ihrer Kachel. Das sieht jeder, der die Kamera
ansehen darf, auch Personen, mit denen sie geteilt ist. Der Besitzer erhält
eine Benachrichtigung, wenn eine Kamera Aufmerksamkeit braucht (Einstellung
*Offline* unter *Benachrichtigungen*, höchstens eine pro Tag und Kamera), und
keine, wenn es vorbei ist: Das Zeichen verschwindet. Bei einer Kamera, die
offline ist, sagt die Zeile, seit wann, frühestens seit dem letzten Start des
Hives.

| Grund | Wann der Hive ihn meldet | Was zu tun ist |
|---|---|---|
| Bitrate gesunken | Ein Stream lieferte in der letzten Stunde weniger als 60 % dessen, was er zu dieser Stunde sonst liefert. „Sonst“ ist dieselbe Uhrzeit (und die Stunden daneben) an den letzten 7 Tagen, eine jeden Abend ruhige Szene ist also normal; der Hive braucht zuerst 3 Tage Verlauf. | Auch eine ruhigere Szene senkt die Bitrate; sieht das Bild falsch aus, prüfen Sie das Kabel oder das PoE-Budget |
| Aufnahmen fehlen | Mehr als 30 Sekunden Aufnahme fehlen in der letzten Stunde, oder drei Prüfungen hintereinander (etwa 15 Minuten) kommt kein neues Segment, während die Kamera online ist | Prüfen Sie das Kabel und aktualisieren Sie dann die Firmware der Kamera |
| Neuverbindungen | Der Stream brach in der letzten Stunde 4-mal oder öfter ab und kam wieder | Prüfen Sie das Kabel oder das PoE-Budget |
| Uhr geht falsch | Die Uhr einer ONVIF-Kamera wich beim letzten Lesen (alle 6 Stunden) mehr als 30 Sekunden von der des Hives ab | Stellen Sie den NTP-Server der Kamera ein |
| Ausfallmuster | An 3 der letzten 7 Tage in derselben Stunde 5 Minuten oder länger offline | Prüfen Sie, was zu dieser Stunde Strom oder Netzwerk der Kamera abschaltet |
| Nachtbild | Nachts (22:00–06:00) fiel die Bitrate unter 60 % der eigenen früheren Nächte und unter 25 % des Tages: Das Bild wurde dunkel | Die IR-Beleuchtung ist vielleicht ausgefallen |
| Stream geändert | Codec oder Auflösung änderten sich in den letzten 24 Stunden, ohne dass jemand die Kamera in Camhive geändert hat | Prüfen Sie die Videoeinstellungen der Kamera und aktualisieren Sie ihre Firmware, wenn sie sie zurückgesetzt hat |

Was nicht zählt: Zeit, in der die Kamera offline war (dafür gibt es eine eigene
Benachrichtigung), Zeit, in der der Hive oder seine Video-Engine nicht lief
(ein Neustart, ein Hochfahren, ein Update), und ein Neustart der Quelle direkt
nachdem Sie die Kamera geändert haben. Verspätete Segmente meldet der Hive
nicht, solange sein Speicher knapp ist; dafür gibt es einen eigenen Hinweis.
Ein Nachtbild verschwindet am Tag; die anderen Gründe verschwinden erst
deutlich jenseits ihrer Schwelle (Bitrate über 80 %, höchstens 5 Sekunden
fehlend, höchstens eine Neuverbindung in der Stunde), damit sie nicht kommen
und gehen. Neuverbindungen zählt der Hive seit seinem letzten Start.

## Personenerkennung und das Video der Kamera

Was die Personenerkennung tut, braucht und übersieht, steht auf
[ihrer eigenen Seite](person-detection.md); hier geht es um die Kamera.

Ein Hive, der Personen erkennt, sieht sich die vollständigen Bilder im Video
einer Kamera an, die *I-Frames* oder *Keyframes*, und zwar im Substream, wenn
es einen gibt. Er braucht mindestens alle 4 Sekunden eines. Viele Kameras
senden sie alle 1 bis 4 Sekunden, dann ist nichts zu tun. Mit einem
*intelligenten Codec* oder einem langen Intervall kommen sie zu selten, und
manche Kameras senden keine.

Bei einer solchen Kamera verwendet der Hive stattdessen die **Einzelbilder**
der Kamera (*Snapshots*): Er fragt sie alle paar Sekunden nach einem Bild, und
nur, solange sich etwas bewegt. Das Bild bleibt auf dem Hive, wie das Video.
Das geht, wenn

- die Kamera [über ONVIF](#kamera-über-onvif-hinzufügen-empfohlen) hinzugefügt
  wurde; von einer mit RTSP-Adresse hinzugefügten bekommt der Hive keine
  Einzelbilder;
- die Kamera Einzelbilder anbietet, unter ihrer eigenen Adresse und auf ihrem
  üblichen Web-Port;
- ihre Anmeldung auf dem Hive sie sehen darf;
- das Einzelbild ein JPEG von höchstens 3840×2160 und 4 MB ist und innerhalb
  von 5 Sekunden ankommt.

Die Seite der Kamera sagt, wenn Einzelbilder verwendet werden. Taugen weder
das Video noch die Einzelbilder, sagt sie, dass die Personenerkennung für
diese Kamera aus ist, warum, und was einzustellen ist. Aufnahme und
Bewegungsereignisse sind davon nicht betroffen.

**Was in jedem Fall hilft**, ist das Video selbst: Stellen Sie in den
Einstellungen der Kamera das I-Frame-Intervall des Substreams auf höchstens 2
Sekunden und schalten Sie intelligente Codecs aus. Vollständige Bilder im
Video sind auch besser als Einzelbilder: Der Hive hat noch eines von dem
Moment, in dem die Bewegung begann, und sieht so auch jemanden, der nur
vorbeigeht. Nach der Änderung braucht der Hive etwa eine Minute, bis er sie
bemerkt.

Lehnt die Kamera die Anmeldung des Hives für Einzelbilder ab oder hat sie
keine, fragt der Hive nach einer Stunde wieder, damit die Kamera das Konto
nicht sperrt. Nachdem Sie die Anmeldung unter *Kamera bearbeiten* geändert
haben, fragt er sofort.

Eine Kamera, die ihre Anmeldung für das Video verschlüsselt annimmt, für
Einzelbilder aber nur
[unverschlüsselt](#eine-kamera-die-ihre-anmeldung-nur-unverschlüsselt-annimmt),
bekommt dafür keine Anmeldung. Stellen Sie in ihren Einstellungen die HTTP- oder
Web-Authentifizierung auf *Digest*.

## PTZ

Schwenken, Neigen und Zoomen funktioniert bei ONVIF-Kameras, die einen
PTZ-Dienst anbieten. Besitzer und Bediener sehen an der geöffneten Kamera ein
Steuerkreuz: Halten Sie eine Richtung gedrückt, um die Kamera zu bewegen,
tippen Sie auf eine gespeicherte Position, um dorthin zu fahren. Reine
RTSP-Kameras lassen sich nicht bewegen.

## Bewegungsempfindlichkeit

Jede Kamera hat eine **Bewegungsempfindlichkeit**: Kamera öffnen → *Kamera
bearbeiten* (nur der Besitzer). Sie bestimmt, wie leicht der Hive an dieser
Kamera auf Bewegung reagiert:

| Empfindlichkeit | Reagiert auf | Gedacht für |
|---|---|---|
| Niedrig | größere Bewegung, die mindestens etwa 4 Sekunden dauert | einen Baum, eine Straße, wechselndes Licht |
| Normal (Standard) | Bewegung von etwa 2 Sekunden | die meisten Kameras |
| Hoch | kleine Bewegung von einer Sekunde | einen ruhigen Raum, ein fernes Tor |

Mit der eigenen Bewegungserkennung der Kamera (ONVIF) verlangt *Niedrig*
zusätzlich, dass die Kamera 3 Sekunden lang Bewegung meldet; *Normal* und
*Hoch* übernehmen die Meldung der Kamera, wie sie kommt. Stellen Sie die
Empfindlichkeit dann auf der Webseite der Kamera ein.

**Beruhigen.** Hat eine Kamera mehr als 20 Bewegungen in einer Stunde, macht
der Hive sie von selbst eine Stufe weniger empfindlich, und das Formular
zeigt *Beruhigt seit 14:10*. Nach einer Stunde ohne Bewegung kehrt sie zu
ihrer Empfindlichkeit zurück. Beides steht in der Aktivität des Hives.
Beruhigen hebt die Schwelle, es beginnen also weniger Bewegungen; die, die
beginnen, stehen wie immer auf der Zeitleiste. Ein Neustart des Hives
beginnt jede Kamera unberuhigt. Mit der eigenen Erkennung der Kamera
verlangt eine beruhigte Kamera eine längere Meldung: 1 Sekunde bei *Hoch*,
3 bei *Normal*, 6 bei *Niedrig*.

Das Feld erscheint auf Hives, die es anbieten (ab v0.1.10). Über die API des
Hives: `PATCH /v0/cameras/{id}` mit `sensitivity` `low`, `normal` oder
`high`. Wie aus Bewegung eine Benachrichtigung wird, steht unter
[Benachrichtigungen](account-and-plans.md#warum-bewegung-ruhig-bleibt).

## Aufnahmeeinstellungen

Die Aufnahme wird in `hive.yaml` auf dem Hive eingestellt: Segmentlänge (10
Minuten), Aufbewahrung in Tagen (30) und die Mindestmenge an freiem Speicher
(10 GB), unter der die ältesten Aufnahmen zuerst entfernt werden. Siehe die
[Konfigurationsreferenz](../../operations/config-reference.md#hive-hiveyaml)
(englisch). Die eigene Aufbewahrung einer Kamera stellen Sie in der App ein
(unten).

### Aufnahmen einer Kamera länger oder kürzer behalten

Eine Kamera kann ihre Aufnahmen eine eigene Anzahl von Tagen behalten statt
des Werts für den ganzen Hive: eine Einfahrtskamera 90 Tage, eine Innenkamera
3.

**In der App** (nur Besitzer): Öffnen Sie die Kamera → *Kamera bearbeiten* →
**Aufnahmen behalten**:

- *Hive-Standard*: Die Kamera folgt dem Wert des ganzen Hives (neue Kameras
  beginnen hier);
- *Anzahl Tage*, dann **Tage**: Ganze Tage von 0 bis 3650 behalten die
  Aufnahmen dieser Kamera so viele Tage; bei 0 bleiben sie, bis die Festplatte
  den Platz braucht.

Wählen Sie wieder *Hive-Standard*, folgt die Kamera wieder dem Wert des ganzen
Hives. Das Feld erscheint bei Hives, die es anbieten (ab v0.1.9); bei älteren
Hives hat das Formular kein solches Feld.

**Über die API des Hives**: `PATCH /v0/cameras/{id}` mit `retention_days`
(nur Besitzer), eine Zahl von 0 bis 3650 oder `null` für den Wert des ganzen
Hives.

Die Änderung gilt beim nächsten Aufräumlauf, innerhalb von fünf Minuten, ohne
Neustart, und das Aktionsprotokoll hält sie fest. Die längste Aufbewahrung
Ihres Tarifs begrenzt die Tage einer Kamera genauso wie den Wert des ganzen
Hives. Die Mindestmenge an freiem Speicher gilt weiter für jede Kamera: Wird
der Platz knapp, gehen die ältesten Aufnahmen zuerst, egal wie lange ihre
Kamera sie behalten soll.

Die eigene Aufbewahrung einer Kamera braucht einen Hive neuer als 0.1.7. Nach
der Rückkehr zu einer älteren Version behält der Hive die Einstellung in seiner
Datenbank, ignoriert sie aber: Jede Kamera folgt dem Wert des ganzen Hives,
sodass eine 90-Tage-Kamera unter einem 30-Tage-Hive beim nächsten Aufräumlauf
die Tage 30–90 verliert. Die Engine-Ports in `hive.yaml` werden auf dieselbe
Weise ignoriert.
