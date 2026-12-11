package locale

// The fork-only features' words (FORK.md), kept out of text.go so that upstream's catalogs merge
// untouched: added to uiEnglish and to each translation as the package starts. Every catalog has
// every key, as text.go's do, so the tests that check the catalogs check these too.

func init() {
	for k, v := range forkEnglish {
		uiEnglish[k] = v
	}
	for lang, words := range forkTranslations {
		cat, ok := uiTranslations[lang]
		if !ok {
			continue
		}
		for k, v := range words {
			cat[k] = v
		}
	}
}

// forkEnglish is the setup page's YouTube cast card (feature/ytcast, feature/setup/ytcast_show.go).
var forkEnglish = map[string]string{
	"web_ytcast_title":             "YouTube cast",
	"web_ytcast_note":              "Lists this device in the YouTube app's Cast button, as a smart TV is, for phones on this network: a video sent to it plays full screen with its sound, and the phone's play, pause, seek and volume reach it.",
	"web_ytcast_needs_video":       "Play videos is off: turn it on under Video for what is cast to play.",
	"web_ytcast_on":                "Show this device in the YouTube app's Cast button",
	"web_ytcast_stops":             "Stop the video when the last phone disconnects",
	"web_ytcast_forget":            "Forget phones",
	"web_ytcast_forget_note":       "A phone that cast here stays paired through YouTube, and can cast again from anywhere. Forget phones unpairs them all; a phone at home finds this device again with its Cast button.",
	"web_ytcast_save_failed":       "The YouTube cast setting could not be saved.",
	"web_ytcast_stops_on":          "stops with the phone",
	"web_ytcast_needs_video_short": "needs Play videos",
}

var forkTranslations = map[string]map[string]string{
	"ca": {
		"web_ytcast_title":             "Emissió de YouTube",
		"web_ytcast_note":              "Mostra aquest dispositiu al botó d'emetre de l'app de YouTube, com un televisor intel·ligent, als telèfons d'aquesta xarxa: un vídeo enviat es reprodueix a pantalla completa amb el so, i reproduir, pausar, avançar i el volum del telèfon hi arriben.",
		"web_ytcast_needs_video":       "Reproduir vídeos està desactivat: activa'l a Vídeo perquè es reprodueixi el que s'hi emet.",
		"web_ytcast_on":                "Mostra aquest dispositiu al botó d'emetre de l'app de YouTube",
		"web_ytcast_stops":             "Atura el vídeo quan es desconnecta l'últim telèfon",
		"web_ytcast_forget":            "Oblida els telèfons",
		"web_ytcast_forget_note":       "Un telèfon que hi ha emès queda vinculat a través de YouTube i pot tornar-hi a emetre des de qualsevol lloc. Oblida els telèfons els desvincula tots; un telèfon a casa troba de nou aquest dispositiu amb el botó d'emetre.",
		"web_ytcast_save_failed":       "No s'ha pogut desar l'ajust d'emissió de YouTube.",
		"web_ytcast_stops_on":          "s'atura amb el telèfon",
		"web_ytcast_needs_video_short": "cal Reproduir vídeos",
	},
	"ca-valencia": {
		"web_ytcast_title":             "Emissió de YouTube",
		"web_ytcast_note":              "Mostra este dispositiu al botó d'emetre de l'aplicació de YouTube, com un televisor intel·ligent, als telèfons d'esta xarxa: un vídeo enviat es reprodueix a pantalla completa amb el so, i reproduir, pausar, avançar i el volum del telèfon hi arriben.",
		"web_ytcast_needs_video":       "Reproduir vídeos està desactivat: activa'l en Vídeo perquè es reproduïsca el que s'hi emet.",
		"web_ytcast_on":                "Mostra este dispositiu al botó d'emetre de l'aplicació de YouTube",
		"web_ytcast_stops":             "Para el vídeo quan es desconnecta l'últim telèfon",
		"web_ytcast_forget":            "Oblida els telèfons",
		"web_ytcast_forget_note":       "Un telèfon que hi ha emés queda vinculat a través de YouTube i pot tornar-hi a emetre des de qualsevol lloc. Oblida els telèfons els desvincula tots; un telèfon a casa troba de nou este dispositiu amb el botó d'emetre.",
		"web_ytcast_save_failed":       "No s'ha pogut guardar l'ajust d'emissió de YouTube.",
		"web_ytcast_stops_on":          "es para amb el telèfon",
		"web_ytcast_needs_video_short": "cal Reproduir vídeos",
	},
	"es": {
		"web_ytcast_title":             "Envío desde YouTube",
		"web_ytcast_note":              "Muestra este dispositivo en el botón de enviar de la app de YouTube, como un televisor inteligente, en los teléfonos de esta red: un vídeo enviado se reproduce a pantalla completa con su sonido, y reproducir, pausar, avanzar y el volumen del teléfono llegan a él.",
		"web_ytcast_needs_video":       "Reproducir vídeos está desactivado: actívalo en Vídeo para que se reproduzca lo que se envía.",
		"web_ytcast_on":                "Mostrar este dispositivo en el botón de enviar de la app de YouTube",
		"web_ytcast_stops":             "Detener el vídeo cuando se desconecta el último teléfono",
		"web_ytcast_forget":            "Olvidar teléfonos",
		"web_ytcast_forget_note":       "Un teléfono que ha enviado aquí queda vinculado a través de YouTube y puede volver a enviar desde cualquier lugar. Olvidar teléfonos los desvincula todos; un teléfono en casa vuelve a encontrar este dispositivo con su botón de enviar.",
		"web_ytcast_save_failed":       "No se pudo guardar el ajuste de envío desde YouTube.",
		"web_ytcast_stops_on":          "se detiene con el teléfono",
		"web_ytcast_needs_video_short": "necesita Reproducir vídeos",
	},
	"fr": {
		"web_ytcast_title":             "Caster depuis YouTube",
		"web_ytcast_note":              "Fait apparaître cet appareil dans le bouton Caster de l'app YouTube, comme un téléviseur connecté, pour les téléphones de ce réseau : une vidéo envoyée est lue en plein écran avec son son, et lecture, pause, avance et volume du téléphone lui parviennent.",
		"web_ytcast_needs_video":       "Lire des vidéos est désactivé : activez-le sous Vidéo pour que ce qui est casté soit lu.",
		"web_ytcast_on":                "Afficher cet appareil dans le bouton Caster de l'app YouTube",
		"web_ytcast_stops":             "Arrêter la vidéo quand le dernier téléphone se déconnecte",
		"web_ytcast_forget":            "Oublier les téléphones",
		"web_ytcast_forget_note":       "Un téléphone qui a casté ici reste associé via YouTube et peut caster à nouveau de n'importe où. Oublier les téléphones les dissocie tous ; un téléphone à la maison retrouve cet appareil avec son bouton Caster.",
		"web_ytcast_save_failed":       "Le réglage de cast YouTube n'a pas pu être enregistré.",
		"web_ytcast_stops_on":          "s'arrête avec le téléphone",
		"web_ytcast_needs_video_short": "nécessite Lire des vidéos",
	},
	"gl": {
		"web_ytcast_title":             "Envío desde YouTube",
		"web_ytcast_note":              "Mostra este dispositivo no botón de enviar da app de YouTube, como un televisor intelixente, nos teléfonos desta rede: un vídeo enviado reprodúcese a pantalla completa co seu son, e reproducir, pausar, avanzar e o volume do teléfono chegan a el.",
		"web_ytcast_needs_video":       "Reproducir vídeos está desactivado: actívao en Vídeo para que se reproduza o que se envía.",
		"web_ytcast_on":                "Mostrar este dispositivo no botón de enviar da app de YouTube",
		"web_ytcast_stops":             "Deter o vídeo cando se desconecta o último teléfono",
		"web_ytcast_forget":            "Esquecer teléfonos",
		"web_ytcast_forget_note":       "Un teléfono que enviou aquí queda vinculado a través de YouTube e pode volver enviar desde calquera lugar. Esquecer teléfonos desvincúlaos todos; un teléfono na casa volve atopar este dispositivo co seu botón de enviar.",
		"web_ytcast_save_failed":       "Non se puido gardar o axuste de envío desde YouTube.",
		"web_ytcast_stops_on":          "detense co teléfono",
		"web_ytcast_needs_video_short": "precisa Reproducir vídeos",
	},
	"it": {
		"web_ytcast_title":             "Trasmissione da YouTube",
		"web_ytcast_note":              "Mostra questo dispositivo nel pulsante Trasmetti dell'app YouTube, come una smart TV, ai telefoni di questa rete: un video inviato viene riprodotto a schermo intero con il suo audio, e riproduci, pausa, avanzamento e volume del telefono gli arrivano.",
		"web_ytcast_needs_video":       "Riproduci video è disattivato: attivalo in Video perché ciò che viene trasmesso sia riprodotto.",
		"web_ytcast_on":                "Mostra questo dispositivo nel pulsante Trasmetti dell'app YouTube",
		"web_ytcast_stops":             "Ferma il video quando si disconnette l'ultimo telefono",
		"web_ytcast_forget":            "Dimentica i telefoni",
		"web_ytcast_forget_note":       "Un telefono che ha trasmesso qui resta associato tramite YouTube e può trasmettere di nuovo da qualsiasi luogo. Dimentica i telefoni li dissocia tutti; un telefono in casa ritrova questo dispositivo con il pulsante Trasmetti.",
		"web_ytcast_save_failed":       "Impossibile salvare l'impostazione di trasmissione da YouTube.",
		"web_ytcast_stops_on":          "si ferma con il telefono",
		"web_ytcast_needs_video_short": "richiede Riproduci video",
	},
	"nl": {
		"web_ytcast_title":             "Casten vanuit YouTube",
		"web_ytcast_note":              "Toont dit apparaat in de castknop van de YouTube-app, zoals een smart-tv, voor telefoons op dit netwerk: een video die je stuurt speelt schermvullend met geluid, en afspelen, pauzeren, spoelen en het volume van de telefoon komen aan.",
		"web_ytcast_needs_video":       "Video's afspelen staat uit: zet het aan onder Video om af te spelen wat gecast wordt.",
		"web_ytcast_on":                "Dit apparaat tonen in de castknop van de YouTube-app",
		"web_ytcast_stops":             "De video stoppen wanneer de laatste telefoon de verbinding verbreekt",
		"web_ytcast_forget":            "Telefoons vergeten",
		"web_ytcast_forget_note":       "Een telefoon die hier gecast heeft, blijft via YouTube gekoppeld en kan overal vandaan opnieuw casten. Telefoons vergeten ontkoppelt ze allemaal; een telefoon thuis vindt dit apparaat weer met zijn castknop.",
		"web_ytcast_save_failed":       "De instelling voor casten vanuit YouTube kon niet worden opgeslagen.",
		"web_ytcast_stops_on":          "stopt met de telefoon",
		"web_ytcast_needs_video_short": "vereist Video's afspelen",
	},
	"ja": {
		"web_ytcast_title":             "YouTube キャスト",
		"web_ytcast_note":              "このネットワーク上のスマートフォンで、YouTube アプリのキャストボタンにこのデバイスをスマートテレビのように表示します。送った動画は音声付きの全画面で再生され、スマートフォンの再生・一時停止・シーク・音量が届きます。",
		"web_ytcast_needs_video":       "動画を再生がオフです。キャストしたものを再生するには「動画」でオンにしてください。",
		"web_ytcast_on":                "YouTube アプリのキャストボタンにこのデバイスを表示",
		"web_ytcast_stops":             "最後のスマートフォンが切断したら動画を停止",
		"web_ytcast_forget":            "スマートフォンを忘れる",
		"web_ytcast_forget_note":       "ここにキャストしたスマートフォンは YouTube を通じてペアリングされたままになり、どこからでも再びキャストできます。「スマートフォンを忘れる」ですべてのペアリングを解除します。自宅のスマートフォンはキャストボタンでこのデバイスを再び見つけられます。",
		"web_ytcast_save_failed":       "YouTube キャストの設定を保存できませんでした。",
		"web_ytcast_stops_on":          "スマートフォンと一緒に停止",
		"web_ytcast_needs_video_short": "動画を再生が必要",
	},
	"de": {
		"web_ytcast_title":             "YouTube-Streaming",
		"web_ytcast_note":              "Zeigt dieses Gerät für Telefone in diesem Netzwerk in der Streaming-Schaltfläche der YouTube-App an, wie einen Smart-TV: Ein gesendetes Video läuft im Vollbild mit Ton, und Wiedergabe, Pause, Spulen und Lautstärke des Telefons kommen an.",
		"web_ytcast_needs_video":       "Videos abspielen ist aus: Schalte es unter Video ein, damit Gestreamtes abgespielt wird.",
		"web_ytcast_on":                "Dieses Gerät in der Streaming-Schaltfläche der YouTube-App anzeigen",
		"web_ytcast_stops":             "Das Video stoppen, wenn sich das letzte Telefon trennt",
		"web_ytcast_forget":            "Telefone vergessen",
		"web_ytcast_forget_note":       "Ein Telefon, das hierher gestreamt hat, bleibt über YouTube gekoppelt und kann von überall wieder streamen. Telefone vergessen entkoppelt alle; ein Telefon zu Hause findet dieses Gerät mit seiner Streaming-Schaltfläche wieder.",
		"web_ytcast_save_failed":       "Die Einstellung für YouTube-Streaming konnte nicht gespeichert werden.",
		"web_ytcast_stops_on":          "stoppt mit dem Telefon",
		"web_ytcast_needs_video_short": "braucht Videos abspielen",
	},
	"ro": {
		"web_ytcast_title":             "Proiectare din YouTube",
		"web_ytcast_note":              "Arată dispozitivul în butonul de proiectare din aplicația YouTube, ca pe un televizor inteligent, pentru telefoanele din această rețea: un videoclip trimis rulează pe tot ecranul, cu sunet, iar redarea, pauza, derularea și volumul de pe telefon ajung la el.",
		"web_ytcast_needs_video":       "Redă videoclipuri e oprit: pornește-l la Video ca să ruleze ce se proiectează.",
		"web_ytcast_on":                "Arată dispozitivul în butonul de proiectare din aplicația YouTube",
		"web_ytcast_stops":             "Oprește videoclipul când se deconectează ultimul telefon",
		"web_ytcast_forget":            "Uită telefoanele",
		"web_ytcast_forget_note":       "Un telefon care a proiectat aici rămâne asociat prin YouTube și poate proiecta din nou de oriunde. Uită telefoanele le dezasociază pe toate; un telefon de acasă găsește din nou dispozitivul cu butonul de proiectare.",
		"web_ytcast_save_failed":       "Setarea de proiectare din YouTube nu a putut fi salvată.",
		"web_ytcast_stops_on":          "se oprește odată cu telefonul",
		"web_ytcast_needs_video_short": "necesită Redă videoclipuri",
	},
	"tr": {
		"web_ytcast_title":             "YouTube yayını",
		"web_ytcast_note":              "Bu ağdaki telefonlarda bu cihazı YouTube uygulamasının Yayınla düğmesinde akıllı TV gibi gösterir: gönderilen video sesiyle tam ekran oynar, telefonun oynat, duraklat, sarma ve ses düzeyi ona ulaşır.",
		"web_ytcast_needs_video":       "Video oynat kapalı: yayınlananın oynaması için Video altında açın.",
		"web_ytcast_on":                "Bu cihazı YouTube uygulamasının Yayınla düğmesinde göster",
		"web_ytcast_stops":             "Son telefonun bağlantısı kesilince videoyu durdur",
		"web_ytcast_forget":            "Telefonları unut",
		"web_ytcast_forget_note":       "Buraya yayın yapmış bir telefon YouTube üzerinden eşli kalır ve her yerden yeniden yayın yapabilir. Telefonları unut hepsinin eşleşmesini kaldırır; evdeki bir telefon bu cihazı Yayınla düğmesiyle yeniden bulur.",
		"web_ytcast_save_failed":       "YouTube yayını ayarı kaydedilemedi.",
		"web_ytcast_stops_on":          "telefonla birlikte durur",
		"web_ytcast_needs_video_short": "Video oynat gerekli",
	},
	"pl": {
		"web_ytcast_title":             "Przesyłanie z YouTube",
		"web_ytcast_note":              "Pokazuje to urządzenie w przycisku przesyłania aplikacji YouTube, jak telewizor smart, telefonom w tej sieci: wysłany film odtwarza się na pełnym ekranie z dźwiękiem, a odtwarzanie, pauza, przewijanie i głośność z telefonu do niego docierają.",
		"web_ytcast_needs_video":       "Odtwarzaj wideo jest wyłączone: włącz je w sekcji Wideo, aby przesyłane filmy były odtwarzane.",
		"web_ytcast_on":                "Pokazuj to urządzenie w przycisku przesyłania aplikacji YouTube",
		"web_ytcast_stops":             "Zatrzymaj film, gdy rozłączy się ostatni telefon",
		"web_ytcast_forget":            "Zapomnij telefony",
		"web_ytcast_forget_note":       "Telefon, który tu przesyłał, pozostaje sparowany przez YouTube i może znowu przesyłać z dowolnego miejsca. Zapomnij telefony usuwa wszystkie parowania; telefon w domu znajdzie to urządzenie ponownie przyciskiem przesyłania.",
		"web_ytcast_save_failed":       "Nie udało się zapisać ustawienia przesyłania z YouTube.",
		"web_ytcast_stops_on":          "zatrzymuje się z telefonem",
		"web_ytcast_needs_video_short": "wymaga Odtwarzaj wideo",
	},
}
