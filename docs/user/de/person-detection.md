# Personenerkennung

*[English](../person-detection.md)*

Kameras melden viel Bewegung, die niemand sehen muss: Wind, Regen,
Scheinwerfer, eine Katze. Solange sich etwas bewegt, sucht der Hive deshalb
auch nach Personen im Bild und markiert die Bewegung, in der er eine findet.

Das ist eine Hilfe, keine Garantie. Die App sagt **Person erkannt** oder
**Keine Person erkannt** und meint genau das:

- *Keine Person erkannt* heißt nicht, dass niemand da war. Der Hive übersieht
  Personen, vor allem kleine und weit entfernte.
- *Person erkannt* kann falsch sein. Auch etwas anderes kann für ihn wie eine
  Person aussehen.

Verlassen Sie sich also nicht allein darauf, und sehen Sie sich die Aufnahme an,
wenn es darauf ankommt: Der Hive zeichnet immer auf, mit Person oder ohne.

Der Hive findet nur Personen. Er sagt nicht, wer jemand ist, und er erkennt
keine Fahrzeuge oder Tiere.

## Ihre Bilder bleiben zu Hause

Das Suchen übernimmt der Computer des Hives selbst, in einem kleinen Programm
neben dem Hive, dem *Detektor*. Kein Bild wird dafür irgendwohin gesendet, und
der Detektor hat keinen Zugang zum Netzwerk. Die Bilder, die er ansieht, werden
sofort verworfen; nur ein kleiner Ausschnitt mit einer gefundenen Person bleibt,
auf der Festplatte des Hives.

- Der Ausschnitt liegt neben der Aufnahme dieses Moments und wird mit ihr
  gelöscht. Mit [verschlüsselten
  Aufnahmen](live-and-archive.md#verschlüsselte-aufnahmen) ist auch er
  verschlüsselt.
- Sie sehen ihn, wie Sie eine Aufnahme sehen: zu Hause direkt vom Hive,
  unterwegs verschlüsselt über unser Relay, das ihn nicht lesen kann.
- Jedes Mal, wenn der Hive in einer Bewegung eine Person erkennt, meldet er
  unserer Cloud die Kamera und die Zeit, damit sie [Sie benachrichtigen
  kann](account-and-plans.md#jede-bewegung-oder-nur-personen). Das tut er
  unabhängig davon, was Sie für Benachrichtigungen eingestellt haben. Die Cloud
  bekommt nie das Bild und nie, wo im Bild die Person ist oder wie sicher sich
  der Hive war.

## Was Sie brauchen

- **Einen Hive unter Linux** ([welches](#welches-linux)), auf einem PC oder
  einem Raspberry Pi 4 oder neuer. **Unter Windows gibt es noch keine
  Personenerkennung**; alles andere funktioniert dort.
- **Hive v0.1.13 oder neuer.** Ältere Versionen erkennen keine Personen.
- **Einmal das Paket selbst.** Ein Hive, den Sie als v0.1.12 oder älter
  installiert haben und der sich seitdem selbst aktualisiert hat, läuft mit der
  neuen Version, hat aber den Detektor nicht: Der Updater dieser Versionen lässt
  ihn weg. Installieren Sie einmal das aktuelle Paket oder Archiv darüber, wie
  unter [Aktualisieren](install-hive.md#aktualisieren) beschrieben. Aufnahmen,
  Einstellungen und Anmeldung bleiben erhalten, und spätere Updates bringen den
  Detektor mit.
- **Eine Kamera, deren Video sich eignet.** Bei vielen Kameras ist nichts zu tun;
  [Personenerkennung und das Video der
  Kamera](cameras.md#personenerkennung-und-das-video-der-kamera) sagt, was bei
  den anderen einzustellen ist.

Die Personenerkennung gehört zu Free, wie alles, was der Hive auf Ihrem eigenen
Computer berechnet. Einzuschalten ist nichts, und es gibt auch keinen Schalter
zum Ausschalten, weder für einen Hive noch für eine einzelne Kamera.

Solange ein Hive keine Personen erkennen kann, zeigt die App dort nichts davon:
keine Markierung, keinen Filter und keine Auswahl bei den Benachrichtigungen.

## Was die App zeigt

Öffnen Sie eine Kamera. Ein Tag, an dem der Hive Personen erkannt hat, zeigt sie
an drei Stellen, und jede spielt die Aufnahme ab fünf Sekunden vor dem Moment, in
dem die Person zuerst zu sehen war. So sehen Sie, wie sie ins Bild kommt:

- **Die Bilder.** *Personen (n)*, direkt unter der Zeitleiste und über den
  Tagen, zeigt von jeder Person den Ausschnitt, die neuesten zuerst, mit der
  Zeit, zu der die Person zuerst zu sehen war. Wenn sich die Kamera live öffnet,
  zeigt ein Handy die Bilder unter der Zeitleiste; am Computer ist meist nur ihr
  oberer Rand zu sehen, und die ganze Reihe steht ein Stück weiter unten.
  Klicken oder tippen Sie auf ein Bild, um abzuspielen. Die Reihe lässt sich zur
  Seite schieben, wenn nicht alle hineinpassen; mit der Tastatur führt Tab
  hinein, und die Pfeiltasten führen an ihr entlang. Jeder Ausschnitt ist der,
  bei dem sich der Hive in dieser Bewegung am sichersten war, und solange die
  Bewegung andauert, kann ein besserer an seine Stelle treten. Ein kleiner
  Ausschnitt bleibt klein: Einen größeren bewahrt der Hive nicht auf.
- **Das Zeichen auf der Zeitleiste.** Wo die Person zuerst zu sehen war, steht
  ein kleines Zeichen einer Person. Mit der Maus darauf, oder wenn Sie es mit
  Tab und den Pfeiltasten erreichen, zeigt es das Bild, bis Sie die Seite
  verschieben; ein Klick spielt ab. Auf dem Handy spielt ein Tippen sofort ab,
  und die Reihe darunter rückt zu dem Bild. Zeichen, die übereinander lägen,
  werden weggelassen; hineingezoomt sehen Sie alle.
- **Die Ereignisliste.** Unter **Ereignisse** steht bei Bewegung mit einer Person
  *Person erkannt*, mit ihrem Bild, der Zeit, zu der die Person zuerst zu sehen
  war, und darunter der Bewegung, zu der sie gehört. *Personen (n)* zeigt nur
  diese, *Alle* wieder alles. Gibt es an diesem Tag keine, steht dort *Keine
  Person erkannt*, und das heißt nicht mehr als [oben](#personenerkennung).

Solange die Aufnahmen gesperrt sind, bleiben die Bilder verborgen: Statt der
Reihe sagt eine Zeile, wie viele Personen es sind, und der Besitzer kann von
dort entsperren. Die Zeichen auf der Zeitleiste und die Ereignisliste zeigen
weiterhin, wann eine Person erkannt wurde. Ab und zu steht statt des Ausschnitts
nur das Zeichen einer Person; es spielt die Aufnahme ab wie jedes andere. Siehe
[Eine Person ohne Bild](#eine-person-ohne-bild).

Personen, mit denen Sie eine Kamera teilen, sehen bei dieser Kamera dasselbe.

**Benachrichtigungen** können nur für Personen kommen, je Kamera einstellbar:
siehe [Jede Bewegung oder nur
Personen](account-and-plans.md#jede-bewegung-oder-nur-personen).

## Wann der Hive hinsieht

Der Detektor arbeitet nur, solange der Hive an einer Kamera Bewegung bemerkt.
Er beginnt mit bis zu drei Bildern, die der Hive vom Anfang der Bewegung
aufgehoben hat, meist ist eines von kurz davor dabei. Danach sieht er höchstens
alle 2,5 Sekunden ein Bild an, und seltener, wenn die Kamera [vollständige
Bilder](cameras.md#personenerkennung-und-das-video-der-kamera) in größeren
Abständen sendet oder der Detektor seinen [Anteil am
Prozessor](#was-es-ihren-computer-kostet) verbraucht hat. Zwischen zwei Bildern
sieht er nichts, ein sehr kurzer Besuch kann ihm also entgehen. Wo der Hive
keine Bewegung bemerkt, sieht er nicht hin: Wer still sitzt oder sich weniger
bewegt, als die [Bewegungsempfindlichkeit](cameras.md#bewegungsempfindlichkeit)
der Kamera verlangt, wird nicht erkannt.

Die Bilder stammen aus dem Video der Kamera, aus ihrem kleineren Substream, wenn
sie einen hat. Eignet sich das nicht, fragt der Hive die Kamera stattdessen nach
[Einzelbildern](cameras.md#personenerkennung-und-das-video-der-kamera); die
beginnen erst, wenn die Bewegung bemerkt ist. Eignet sich beides nicht, ist die
Erkennung für diese Kamera aus, und ihre Seite sagt, warum und was einzustellen
ist.

## Wie gut er Personen findet

Was wir bisher gemessen haben, ist ein kleiner Test und kein Versprechen. Die
Testbilder sind Fotos und Standbilder aus Überwachungs- und Wildkameras, alle
von Wikimedia Commons und keines von einer Kamera an einem Hive: Straßen und
Plätze am Tag, Nachtszenen, Stürme, leere Einfahrten, Tiere.

| Testbilder | Eine Person erkannt in |
|---|---|
| 22 mit Personen, bei Tag und bei Nacht, viele davon klein oder weit entfernt | 13 |
| 39 ohne Person: 20 leere Szenen, 19 mit Tieren | 0 |

Was das sagt und was nicht:

- **Übersehene Personen sind normal.** Die meisten Bilder, auf denen der Hive
  niemanden fand, zeigen kleine, ferne Figuren oder Menschen von weit oben. Die
  drei übrigen sind durch Nachtsichtgeräte aufgenommen, und auf einem davon ist
  die Person nah: Nähe zur Kamera ist keine Garantie. Wer im Bild bleibt, wird
  mehrmals angesehen, aber eine Figur, die auf einem Bild zu klein ist, ist es
  auch auf dem nächsten.
- **Wie oft der Hive bei echten Kameras etwas anderes für eine Person hält, ist
  noch nicht gemessen.** Die zweite Zeile der Tabelle sagt darüber wenig: Es
  sind wenige Bilder, und die Schwelle des Detektors haben wir mit denselben
  Bildern gewählt. Rechnen Sie mit Fehlalarmen.
- **Nacht im eigenen Infrarotlicht einer Kamera** kommt im Test für Personen
  nicht vor.

Wir werden mit Aufnahmen echter Kameras messen. Dann können sich die Zahlen hier
ändern, und auch die Schwelle.

## Was es Ihren Computer kostet

Solange sich nichts bewegt, nur den Arbeitsspeicher. Bei Bewegung:

| | Raspberry Pi 400 | Laptop (AMD Ryzen 7 3700U) |
|---|---|---|
| Prozessorzeit pro Bild | 0,24 bis 0,31 s | 0,04 s |
| Anteil eines Kerns, solange eine Kamera Bewegung sieht | 10 bis 12 % | 1,5 % |
| Arbeitsspeicher des Detektors | 26 MiB | 34 MiB |

Das gilt für Bilder mit 640×360, einer üblichen Größe des Substreams. Große
Einzelbilder kosten mehr: Für eines in 4K braucht der Laptop zwei- bis dreimal
so lange, und der Arbeitsspeicher des Detektors kann für einen Moment auf etwa
105 MiB steigen. Der Raspberry Pi hat während des Tests vielleicht aufgezeichnet,
seine Prozessorzeiten können also etwas zu hoch sein. Der Pi 400 hat den
Prozessor des Pi 4, etwas höher getaktet als frühe Pi 4; andere Modelle sind
nicht gemessen.

Der Detektor lässt der Aufnahme den Vortritt: Er läuft mit niedriger Priorität
und nimmt über jede Minute gerechnet höchstens 30 % eines Kerns, für alle
Kameras zusammen. Auf dem Raspberry Pi reicht das für zwei bis drei Kameras mit
Bewegung im selben Moment. Sind es mehr, sieht er bei jeder seltener hin, und
wer nur vorbeigeht, wird leichter übersehen.

## Wenn die Erkennung pausiert

Fällt der Detektor innerhalb von zehn Minuten dreimal aus, pausiert der Hive ihn
für eine Stunde und versucht es dann wieder. Aufnahme und Bewegung laufen
weiter. Der Besitzer liest auf der Seite des Hives und auf der jeder Kamera,
seit wann die Erkennung pausiert, warum, und was zu tun ist; Personen, mit denen
die Kamera geteilt ist, lesen nur, dass sie pausiert. Eine Kamera mit *Nur
Personen* meldet in dieser Zeit Bewegung und sagt dazu, dass sie nicht auf
Personen geprüft wurde.

| Die App sagt | Was zu tun ist |
|---|---|
| Der Detektor und der Hive haben verschiedene Versionen | Installieren Sie die aktuelle Version des Hives neu |
| Der Hive konnte den Detektor nicht vom Rest des Computers abschotten | Aktualisieren Sie den Hive und das Betriebssystem des Computers. Ohne diesen Schutz startet der Hive den Detektor nicht |
| Der Detektor ist nicht gestartet | Starten Sie den Hive neu; hilft das nicht, installieren Sie seine aktuelle Version neu. Bei einem alten Linux siehe [unten](#welches-linux) |
| Der Detektor ist mehrmals abgestürzt | Zunächst nichts. Passiert es öfter, aktualisieren Sie den Hive |
| Der Detektor brauchte zu lange | Wahrscheinlich ist der Computer ausgelastet. Passiert es öfter, schließen Sie andere Programme darauf |
| Der Detektor brauchte mehr Speicher, als er verwenden darf | Zunächst nichts. Passiert es öfter, aktualisieren Sie den Hive |
| Der Detektor gab Antworten, die der Hive nicht lesen konnte | Zunächst nichts. Passiert es öfter, aktualisieren Sie den Hive |
| Das Konto `camhive-detect` darf mehr, als es soll | Unter diesem Konto läuft der Detektor, und es muss für ihn allein da sein: keine Anmeldung, kein Passwort, keine andere Gruppe. Das [Log des Hives](troubleshooting.md#logs) nennt den Grund; beheben Sie ihn und starten Sie den Hive neu: Vorher versucht er es nicht wieder |
| Die Dateien des Detektors sind nicht die, die zu dieser Version des Hives gehören | Installieren Sie die aktuelle Version des Hives neu |
| Der Ordner `/var/lib/camhive-detect` oder ein Ordner darüber ist kein gewöhnlicher Ordner oder kann von jemand anderem als dem Administrator geändert werden | Das [Log des Hives](troubleshooting.md#logs) nennt den Ordner. Oft ist `/var` oder `/var/lib` ein Link auf eine andere Festplatte: Verwenden Sie stattdessen einen Bind-Mount. Der Hive versucht es innerhalb einer Stunde wieder |
| Der Detektor ist mehrmals hintereinander ausgefallen | Die App kennt den Grund nicht, vielleicht weil sie älter ist als der Hive: Laden Sie sie neu. Der Hive versucht es innerhalb einer Stunde wieder |

Dass die Erkennung für **eine Kamera** aus ist, hat andere Gründe; die Seite
dieser Kamera nennt sie: siehe [Personenerkennung und das Video der
Kamera](cameras.md#personenerkennung-und-das-video-der-kamera).

## Die App zeigt nichts von Personen

- Läuft der Hive unter Windows? Dort gibt es noch keine Erkennung.
- Zeigt Hive → *Einstellungen* v0.1.13 oder neuer? Dann installieren Sie einmal
  das aktuelle Paket oder Archiv, wie unter
  [Was Sie brauchen](#was-sie-brauchen).
- Ist der Hive gerade erst gestartet? Geben Sie ihm eine Minute.
- Sonst suchen Sie im [Log des Hives](troubleshooting.md#logs) nach
  `object detect`: Diese Zeilen sagen, ob der Detektor läuft, und wenn nicht,
  warum.

## Eine Person ohne Bild

Der Ausschnitt wird nur neben einer Aufnahme desselben Moments aufbewahrt. Hat
der Hive keine, zum Beispiel weil die Kamera gerade ausgefallen war, oder kann er
den Ausschnitt nicht schreiben, zeigt die App an seiner Stelle das Zeichen einer
Person. Die Bewegung, die Zeit und alles, was aufgenommen wurde, sind da wie
sonst auch.

Hives bis v0.1.13 konnten den Ausschnitt auch verlieren, während sie aufnahmen:
solange im Archiv eine Aufnahme aus der Zukunft lag, die eine zeitweise
vorgehende Computeruhr hinterlassen hatte, oder auf einem Datenträger, der die
Zeit einer Datei nicht nachführt, während sie geschrieben wird. Neuere Versionen
verlieren weniger, aber noch immer einige:

- Wird die Uhr des Computers zurückgestellt, können die Ausschnitte fehlen, bis
  der Hive seine nächste Aufnahmedatei beginnt. Das dauert höchstens 10 Minuten,
  sofern Sie die Länge der Dateien (`segment_minutes`) nicht geändert haben, und
  bei verschlüsselten Aufnahmen höchstens 2 Minuten.
- Manche Datenträger, am ehesten Netzlaufwerke, zeigen weder die Zeit noch die
  Größe einer Datei an, die gerade geschrieben wird. Dort kann der Hive nicht
  erkennen, dass er aufnimmt.

Ein verlorener Ausschnitt lässt sich nicht nachträglich herstellen; spielen Sie
stattdessen die Aufnahme ab.

Neuere Versionen nennen auch den Grund. Etwa eine Minute nach dem Ende der
Bewegung steht im [Log des Hives](troubleshooting.md#logs) eine Zeile
`a person without a picture` mit der Kamera, der Zeit und unter `err` dem Grund.
Unter Linux:

```bash
journalctl -u camhive-hive | grep "a person without a picture"
```

## Welches Linux

Der Detektor braucht ein 64-Bit-Linux mit glibc 2.31 oder neuer: Debian 11,
Raspberry Pi OS Bullseye, Ubuntu 20.04 oder etwas Neueres.

Er liest Bilder von Kameras, und einer Kamera ist nicht zu trauen. Deshalb
sperrt der Hive ihn ein: Auf jedem unterstützten Linux läuft er unter einem
eigenen Konto, ohne Netzwerk, und darf weder Dateien öffnen noch Programme
starten. Zwei weitere Schichten hängen von Ihrem System ab. Ohne sie
funktioniert die Erkennung genauso; der Schutz ist schwächer:

| Zusätzlicher Schutz | Voll wirksam mit | Schwächer unter |
|---|---|---|
| Eine zweite Sperre für alle Dateien (*Landlock*) | Linux 5.13 oder neuer, wenn der Kernel damit gebaut ist | Debian 11 und Ubuntu 20.04 mit ihrem ursprünglichen Kernel (5.10 und 5.4). Raspberry Pi OS: Sein Kernel ist ohne sie gebaut, und keine Boot-Option schaltet sie ein |
| Eine feste Grenze von 300 MiB Arbeitsspeicher | Linux 5.7 oder neuer und systemd mit cgroups v2 und deren Speicher-Controller | Ubuntu 20.04 mit seinem ursprünglichen Kernel (5.4). Raspberry Pi OS startet, soweit wir wissen, ohne den Speicher-Controller; `cgroup_enable=memory` in der Kernel-Befehlszeile schaltet ihn ein |

Ohne die feste Grenze prüft der Hive den Speicher jede Sekunde und beendet einen
Detektor, der zu viel nimmt. Die feste Grenze braucht auch eine Einstellung des
Hive-Dienstes, die ein aus einem Archiv von v0.1.12 oder älter eingerichteter
Dienst nicht hat: Richten Sie ihn einmal neu ein, wie unter
[Aktualisieren](install-hive.md#aktualisieren) beschrieben.

**Was davon Sie haben,** steht im [Log des Hives](troubleshooting.md#logs) in der
Zeile `object detector is ready`:

- `landlock` ist 0 ohne die zweite Sperre und eine höhere Zahl mit ihr.
- `memory` sagt `capped in …` mit der festen Grenze und `bound, no cap` ohne sie.
  Dann nennt eine frühere Zeile den Grund.

`uname -r` zeigt die Version Ihres Kernels.
