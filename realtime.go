package main

// Temps réel (GTFS-RT) : retards, trains supprimés, arrêts non desservis et messages voyageurs, ajoutés aux
// trajets de /search et lisibles par train sur /realtime.
//
// Désactivé par défaut. REALTIME=SNCF,NS,RENFE,EUROSTAR,TRENITALIA,PKP,IRISH_RAIL,SNCB active les compagnies voulues (REALTIME_SNCF=1, ancien réglage,
// vaut REALTIME=SNCF) ; REALTIME_REFRESH=60s règle le rythme.
// Le temps réel ne modifie jamais le réseau théorique : chaque flux est gardé à part, en mémoire, remplacé en
// entier à chaque téléchargement (instantané complet), et appliqué au moment de répondre. Un train est retrouvé
// par sa compagnie + son numéro + sa date de départ ; une gare par son code UIC (SNCF) ou son heure prévue.
// Si une compagnie ne répond plus, ses trains sont renvoyés avec l'horaire théorique seul.
// Trenitalia n'a pas de flux complet : ses trains sont demandés un par un (realtime_trenitalia.go).
// Irish Rail : interrogé train par train lui aussi (realtime_ireland.go). SNCB : flux à clé (realtime_sncb.go).
// Pologne : flux sans numéro ni heure prévue, complété par le GTFS du même producteur (realtime_poland.go).

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	rtMaxBytes = 32 << 20         // garde-fou contre un téléchargement aberrant
	rtMaxAge   = 10 * time.Minute // au-delà, l'instantané n'est plus montré (horaire théorique seul)
)

var (
	// "OCESN6193F1187_F:OUI:..." -> 6193 ; aussi OCESA, OCEEA, OCELO, OCEBO (TER de certaines régions)
	reSNCFNumber   = regexp.MustCompile(`^OCE[A-Z]{2}0*(\d+)[A-Z]`)
	reSNCFUIC      = regexp.MustCompile(`(\d{7})\d$`)                     // "StopPoint:OCETGV INOUI-87686006" -> 8768600
	reRenfeTrip    = regexp.MustCompile(`^0*(\d+)\d(\d{4}-\d{2}-\d{2})$`) // "0146012026-11-08" -> 1460, 2026-11-08
	reEurostarTrip = regexp.MustCompile(`^0*(\d+)-(\d{2})(\d{2})$`)       // "9015-1108" -> 9015, 08/11
	reHTMLTag      = regexp.MustCompile(`<[^>]+>`)
	reSpaces       = regexp.MustCompile(`\s+`)
)

// rtSource : une compagnie et la façon de lire son flux.
type rtSource struct {
	op       string // opérateur du réseau (Leg.Operator)
	tripURL  string
	alertURL string // "" : pas de messages rattachés aux trains
	// key : numéro du train et date de départ (AAAA-MM-JJ) à partir du trajet du flux. number : numéro donné par
	// l'extension OVapi (NS), vide ailleurs. date vide accepté pour les messages.
	key func(tripID, startDate, number string) (num, date string, ok bool)
	// uic : code UIC à 7 chiffres d'un arrêt du flux, "" si le flux n'en donne pas (gare retrouvée par l'heure
	// ou par sa position dans le trajet)
	uic func(stopID string) string
	// inlineAlerts : les messages sont dans le même fichier que les retards (Eurostar)
	inlineAlerts bool
	// seqMatch : les positions d'arrêt du flux (stop_sequence) sont celles du réseau (Eurostar : GTFS repris tel quel,
	// positions continues depuis 1). NS numérote selon son propre GTFS (points de passage compris) : non utilisées.
	seqMatch bool
	// horizonDays : au-delà de ce nombre de jours après aujourd'hui, seuls les trains supprimés et les arrêts non
	// desservis sont gardés (Eurostar : retards et messages annoncés longtemps à l'avance non montrés). 0 : tout.
	horizonDays int
	// aliases : autres compagnies du réseau servies par ce flux (Pologne : PolRegio, Koleje Mazowieckie...)
	aliases []string
	// numKey : numéro du réseau ramené à la clé du flux (Pologne : "EIP 5406" de PKP -> "PKP:5406") ; nil : tel quel
	numKey func(op, number string) string
	// keys : remplace key quand le flux doit être complété (Pologne : heures prévues et numéros tirés du GTFS) ;
	// renvoie les numéros du train (plusieurs possibles), aucun pour l'ignorer
	keys func(tripID, startDate string, t *rtTrain) []string
	// prepare : appelé avant chaque téléchargement (Pologne : GTFS du jour rechargé une fois par jour)
	prepare func(ctx context.Context, rt *Realtime) error
	// minEvery : rythme minimal de ce flux, s'il est lourd (0 : celui de REALTIME_REFRESH)
	minEvery time.Duration
	// Flux à clé (SNCB) : adresse et clé lues dans l'environnement au démarrage ; sans elles, la compagnie est
	// ignorée (signalé dans les logs). keyHeader : en-tête HTTP qui porte la clé.
	urlEnv, alertURLEnv, keyEnv, keyHeader string
	apiKey                                 string
}

func isoDate(yyyymmdd string) string {
	if len(yyyymmdd) != 8 {
		return ""
	}
	return yyyymmdd[:4] + "-" + yyyymmdd[4:6] + "-" + yyyymmdd[6:]
}

var rtSources = map[string]rtSource{
	// SNCF (transport.data.gouv.fr) : numéro dans trip_id, gares par code UIC, messages par train
	"SNCF": {
		op:       "SNCF",
		tripURL:  "https://proxy.transport.data.gouv.fr/resource/sncf-gtfs-rt-trip-updates",
		alertURL: "https://proxy.transport.data.gouv.fr/resource/sncf-gtfs-rt-service-alerts",
		key: func(tripID, startDate, _ string) (string, string, bool) {
			m := reSNCFNumber.FindStringSubmatch(tripID)
			return firstOr(m, 1), isoDate(startDate), m != nil
		},
		uic: func(stopID string) string { return firstOr(reSNCFUIC.FindStringSubmatch(stopID), 1) },
	},
	// NS (OVapi, trains des Pays-Bas) : numéro dans l'extension OVapi du trajet ; gares retrouvées par l'heure
	"NS": {
		op:      "NS",
		tripURL: "https://gtfs.ovapi.nl/nl/trainUpdates.pb",
		key: func(_, startDate, number string) (string, string, bool) {
			return number, isoDate(startDate), number != ""
		},
		uic: func(string) string { return "" },
	},
	// Renfe grandes lignes (AVE, Alvia, Avlo...) : trip_id = numéro + variante + date ; un seul retard par train
	"RENFE": {
		op:      "RENFE",
		tripURL: "https://gtfsrt.renfe.com/trip_updates_LD.pb",
		key: func(tripID, _, _ string) (string, string, bool) {
			m := reRenfeTrip.FindStringSubmatch(tripID)
			return firstOr(m, 1), firstOr(m, 2), m != nil
		},
		uic: func(string) string { return "" },
	},
	// Eurostar : trip_id = numéro + "-" + MMJJ ; retards sans heure, arrêts désignés par leur position dans le
	// trajet (stop_sequence) ; suppressions annoncées plusieurs semaines à l'avance ; messages par train et par date
	"EUROSTAR": {
		op:       "EUROSTAR",
		tripURL:  "https://integration-storage.dm.eurostar.com/gtfs-prod/gtfs_rt_v2.bin",
		alertURL: "", // messages dans le même fichier que les retards
		key: func(tripID, startDate, _ string) (string, string, bool) {
			m := reEurostarTrip.FindStringSubmatch(tripID)
			if m == nil {
				return "", "", false
			}
			date := isoDate(startDate)
			if date == "" { // messages : année déduite du jour (le flux couvre les semaines à venir)
				now := time.Now()
				y := now.Year()
				if d, err := time.Parse("2006-0102", fmt.Sprintf("%d-%s%s", y, m[2], m[3])); err == nil && now.Sub(d) > 180*24*time.Hour {
					y++
				}
				date = fmt.Sprintf("%d-%s-%s", y, m[2], m[3])
			}
			return m[1], date, true
		},
		uic:          func(string) string { return "" },
		inlineAlerts: true,
		seqMatch:     true,
		horizonDays:  1, // aujourd'hui et demain : tout ; ensuite, seulement les suppressions
	},
}

func firstOr(m []string, i int) string {
	if len(m) > i {
		return m[i]
	}
	return ""
}

// rtStop : un arrêt d'un train dans le flux (heures en secondes Unix, 0 = absente).
type rtStop struct {
	uic               string // code UIC à 7 chiffres, comme les gares du réseau ("8768600") ; "" si inconnu
	seq               int    // position dans le trajet (stop_sequence, 1 = gare de départ) ; 0 si absente
	arrSched, arrReal int64
	depSched, depReal int64
	// retards seuls (s), quand le flux ne donne pas d'heure (Eurostar)
	arrDelay, depDelay       int64
	hasArrDelay, hasDepDelay bool
	skipped                  bool
}

type rtTrain struct {
	cancelled bool
	stops     []rtStop
	delay     int64 // retard global du train (s), quand le flux le donne (Renfe)
	hasDelay  bool
	messages  []string
}

type rtSnapshot struct {
	trains   map[string]*rtTrain // "6193|2026-11-06"
	feedTime time.Time           // horodatage du flux
}

func rtKey(number, date string) string { return strings.TrimLeft(number, "0") + "|" + date }

// rtFeed : le flux d'une compagnie et son dernier instantané.
type rtFeed struct {
	src rtSource
	cur atomic.Pointer[rtSnapshot]

	mu        sync.Mutex
	lastCheck time.Time
	lastError string
}

type Realtime struct {
	feeds    []*rtFeed
	byOp     map[string]*rtFeed
	onDemand map[string]*rtOnDemand // compagnies interrogées train par train (Trenitalia)
	every    time.Duration
	client   *http.Client
}

// newRealtime : compagnies demandées (noms de rtSources) ; les inconnues sont signalées et ignorées.
func newRealtime(ops []string, every time.Duration) *Realtime {
	rt := &Realtime{byOp: map[string]*rtFeed{}, onDemand: map[string]*rtOnDemand{}, every: every, client: &http.Client{Timeout: 30 * time.Second}}
	for _, op := range ops {
		op = strings.ToUpper(strings.TrimSpace(op))
		if onDemandFetchers[op] != nil {
			if rt.onDemand[op] == nil {
				rt.onDemand[op] = newOnDemand(op, rt)
			}
			continue
		}
		src, ok := rtSources[op]
		if !ok {
			if op != "" {
				log.Printf("temps réel : compagnie %q inconnue, ignorée", op)
			}
			continue
		}
		if src.urlEnv != "" || src.keyEnv != "" {
			if src.urlEnv != "" {
				src.tripURL = os.Getenv(src.urlEnv)
			}
			if src.alertURLEnv != "" {
				src.alertURL = os.Getenv(src.alertURLEnv)
			}
			if src.keyEnv != "" {
				src.apiKey = os.Getenv(src.keyEnv)
			}
			if src.tripURL == "" || (src.keyEnv != "" && src.apiKey == "") {
				log.Printf("temps réel %s ignoré : %s et %s à régler (adresse et clé du flux)", op, src.urlEnv, src.keyEnv)
				continue
			}
		}
		if rt.byOp[src.op] == nil {
			f := &rtFeed{src: src}
			rt.feeds = append(rt.feeds, f)
			rt.byOp[src.op] = f
			for _, a := range src.aliases {
				if rt.byOp[a] == nil {
					rt.byOp[a] = f
				}
			}
		}
	}
	return rt
}

// enabled : au moins une compagnie suivie
func (rt *Realtime) enabled() bool { return len(rt.feeds) > 0 || len(rt.onDemand) > 0 }

func (rt *Realtime) operators() []string {
	out := make([]string, 0, len(rt.feeds)+len(rt.onDemand))
	for _, f := range rt.feeds {
		out = append(out, f.src.op)
	}
	for op := range rt.onDemand {
		out = append(out, op)
	}
	return out
}

// lookup : le train d'une compagnie (numéro, date de montée), depuis son flux ou le cache des demandes ; nil sinon.
func (rt *Realtime) lookup(op, number string, boarding time.Time) *rtTrain {
	if rt == nil {
		return nil
	}
	if od := rt.onDemand[op]; od != nil {
		return od.cached(number, boarding)
	}
	if snap := rt.snapshot(op); snap != nil {
		if k := rt.byOp[op].src.numKey; k != nil {
			number = k(op, number)
		}
		return snap.train(number, boarding)
	}
	return nil
}

// run : une boucle d'actualisation par compagnie (lancée par main dans une goroutine).
func (rt *Realtime) run() {
	for _, f := range rt.feeds {
		go rt.loop(f)
	}
}

func (rt *Realtime) loop(f *rtFeed) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		err := rt.refresh(ctx, f)
		cancel()
		f.mu.Lock()
		f.lastCheck = time.Now()
		if err != nil {
			if f.lastError == "" { // une seule ligne de log par panne, pas une par minute
				log.Printf("temps réel %s indisponible : %v", f.src.op, err)
			}
			f.lastError = err.Error()
		} else {
			if f.lastError != "" {
				log.Printf("temps réel %s rétabli", f.src.op)
			}
			f.lastError = ""
		}
		f.mu.Unlock()
		time.Sleep(max(rt.every, f.src.minEvery))
	}
}

func (rt *Realtime) download(ctx context.Context, url string) ([]byte, error) {
	return rt.downloadMax(ctx, url, rtMaxBytes)
}

// downloadFeed : flux d'une compagnie, avec sa clé si elle en a une
func (rt *Realtime) downloadFeed(ctx context.Context, url string, src rtSource) ([]byte, error) {
	if src.apiKey == "" {
		return rt.download(ctx, url)
	}
	return rt.downloadMax(ctx, url, rtMaxBytes, src.keyHeader, src.apiKey)
}

// downloadMax : header, valeur, ... en-têtes en plus
func (rt *Realtime) downloadMax(ctx context.Context, url string, maxBytes int64, headers ...string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "TrainNomad (temps réel)")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := rt.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s : HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBytes))
}

func (rt *Realtime) refresh(ctx context.Context, f *rtFeed) error {
	if f.src.prepare != nil {
		if err := f.src.prepare(ctx, rt); err != nil {
			return err
		}
	}
	data, err := rt.downloadFeed(ctx, f.src.tripURL, f.src)
	if err != nil {
		return err
	}
	feedTime, trains, err := parseTripUpdates(data, f.src)
	if err != nil {
		return err
	}
	if old := f.cur.Load(); old != nil && !feedTime.After(old.feedTime) {
		return nil // flux inchangé depuis le dernier passage
	}
	// Les messages sont un plus : sans eux, les retards sont publiés quand même.
	var alerts []byte
	if f.src.inlineAlerts {
		alerts = data
	} else if f.src.alertURL != "" {
		alerts, _ = rt.downloadFeed(ctx, f.src.alertURL, f.src)
	}
	if alerts != nil {
		if msgs, err := parseAlerts(alerts, feedTime.Unix(), f.src); err == nil {
			// messages par numéro (SNCF : valables tous les jours où le train roule) ou par numéro + date (Eurostar)
			for key, t := range trains {
				t.messages = append(append([]string{}, msgs[key[:strings.IndexByte(key, '|')]]...), msgs[key]...)
				if len(t.messages) == 0 {
					t.messages = nil
				}
			}
		}
	}
	if f.src.horizonDays > 0 {
		limitHorizon(trains, time.Now().In(parisTZ()).AddDate(0, 0, f.src.horizonDays).Format("2006-01-02"))
	}
	f.cur.Store(&rtSnapshot{trains: trains, feedTime: feedTime})
	return nil
}

// limitHorizon : pour les trains partant après lastDay (AAAA-MM-JJ), ne garde que la suppression du train et les
// arrêts non desservis ; les retards et messages annoncés si longtemps à l'avance sont retirés.
func limitHorizon(trains map[string]*rtTrain, lastDay string) {
	for key, t := range trains {
		if key[strings.IndexByte(key, '|')+1:] <= lastDay {
			continue
		}
		skipped := false
		for i := range t.stops {
			st := &t.stops[i]
			skipped = skipped || st.skipped
			st.arrReal, st.depReal = 0, 0
			st.arrDelay, st.depDelay, st.hasArrDelay, st.hasDepDelay = 0, 0, false, false
		}
		t.delay, t.hasDelay = 0, false
		if !t.cancelled && !skipped {
			delete(trains, key) // rien d'utile si loin : horaire théorique
		} else if !t.cancelled {
			t.messages = nil
		}
	}
}

// snapshot : l'instantané courant d'une compagnie, ou nil (compagnie non suivie, flux absent ou trop ancien).
func (rt *Realtime) snapshot(op string) *rtSnapshot {
	if rt == nil {
		return nil
	}
	f := rt.byOp[op]
	if f == nil {
		return nil
	}
	s := f.cur.Load()
	if s == nil || time.Since(s.feedTime) > rtMaxAge {
		return nil
	}
	return s
}

// status : état global (heure du flux le plus récent, trains suivis) et détail par compagnie.
func (rt *Realtime) status() map[string]any {
	out := map[string]any{"operators": rt.operators(), "refresh": rt.every.String()}
	feeds := map[string]any{}
	var latest time.Time
	total, fresh := 0, false
	for op, od := range rt.onDemand {
		st := od.status()
		if n := st["trains"].(int); st["fresh"] == true && n > 0 {
			fresh = true
			total += n
		}
		feeds[op] = st
	}
	for _, f := range rt.feeds {
		f.mu.Lock()
		st := map[string]any{}
		if s := f.cur.Load(); s != nil {
			ok := time.Since(s.feedTime) <= rtMaxAge
			st["updated"] = fmtTime(s.feedTime.In(parisTZ()))
			st["trains"] = len(s.trains)
			st["fresh"] = ok
			if ok {
				fresh = true
				total += len(s.trains)
				if s.feedTime.After(latest) {
					latest = s.feedTime
				}
			}
		}
		if !f.lastCheck.IsZero() {
			st["last_check"] = fmtTime(f.lastCheck.In(parisTZ()))
		}
		if f.lastError != "" {
			st["error"] = f.lastError
		}
		f.mu.Unlock()
		feeds[f.src.op] = st
	}
	out["feeds"] = feeds
	out["fresh"] = fresh
	out["trains"] = total
	if !latest.IsZero() {
		out["updated"] = fmtTime(latest.In(parisTZ()))
	}
	return out
}

var parisOnce sync.Once
var parisLoc *time.Location

func parisTZ() *time.Location {
	parisOnce.Do(func() {
		var err error
		if parisLoc, err = time.LoadLocation("Europe/Paris"); err != nil {
			parisLoc = time.UTC
		}
	})
	return parisLoc
}

// ---------------------------------------------------------------------------------------------------
// Application aux trajets de /search

type LegRealtime struct {
	Status            string   `json:"status"` // "on_time" | "delayed" | "cancelled" | "stop_skipped"
	Departure         string   `json:"departure,omitempty"`
	Arrival           string   `json:"arrival,omitempty"`
	DelayDepartureMin int      `json:"delay_departure_min"`
	DelayArrivalMin   int      `json:"delay_arrival_min"`
	Messages          []string `json:"messages,omitempty"`
}

type JourneyRealtime struct {
	Status            string `json:"status"` // "on_time" | "delayed" | "connection_at_risk" | "disrupted"
	Departure         string `json:"departure,omitempty"`
	Arrival           string `json:"arrival,omitempty"`
	DelayDepartureMin int    `json:"delay_departure_min"`
	DelayArrivalMin   int    `json:"delay_arrival_min"`
}

func parseFmt(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02T15:04:05-07:00", s)
	return t, err == nil && s != ""
}

func delayMin(real int64, theo time.Time) int {
	return int(math.Round(float64(real-theo.Unix()) / 60))
}

// find : l'arrêt du flux correspondant à une gare du trajet (même code UIC, heure prévue la plus proche ;
// à défaut, même heure prévue).
func (t *rtTrain) find(stationID string, theo time.Time) *rtStop {
	uic := strings.TrimPrefix(stationID, "station:")
	var best *rtStop
	bestDiff := int64(30 * 60)
	for i := range t.stops {
		st := &t.stops[i]
		if st.uic == "" || st.uic != uic {
			continue
		}
		sched := st.depSched
		if sched == 0 {
			sched = st.arrSched
		}
		d := sched - theo.Unix()
		if d < 0 {
			d = -d
		}
		if st.arrSched != 0 && st.arrSched == theo.Unix() || st.depSched != 0 && st.depSched == theo.Unix() {
			d = 0
		}
		if d <= bestDiff {
			best, bestDiff = st, d
		}
	}
	if best != nil {
		return best
	}
	for i := range t.stops {
		if st := &t.stops[i]; st.depSched == theo.Unix() || st.arrSched == theo.Unix() {
			return st
		}
	}
	return nil
}

// bySeq : l'arrêt du flux à une position du trajet (1 = gare de départ), quand le flux numérote ses arrêts.
func (t *rtTrain) bySeq(seq int) *rtStop {
	if seq <= 0 {
		return nil
	}
	for i := range t.stops {
		if t.stops[i].seq == seq {
			return &t.stops[i]
		}
	}
	return nil
}

// delayAt : retard (s) du train à une heure prévue (ou une position seq du trajet, 0 si inconnue), pour une gare
// absente du flux : celui du dernier arrêt connu avant, sinon du premier arrêt connu, sinon le retard global du
// train (Renfe).
func (t *rtTrain) delayAt(theo int64, seq int) (int64, bool) {
	var last, first int64
	hasLast, hasFirst := false, false
	seen := func(delay int64, before bool) {
		if !hasFirst {
			first, hasFirst = delay, true
		}
		if before {
			last, hasLast = delay, true
		}
	}
	for _, st := range t.stops {
		for _, ev := range [2][2]int64{{st.arrSched, st.arrReal}, {st.depSched, st.depReal}} {
			if ev[0] != 0 && ev[1] != 0 {
				seen(ev[1]-ev[0], ev[0] <= theo)
			}
		}
		// retards sans heure (Eurostar) : rangés par position dans le trajet
		before := seq > 0 && st.seq > 0 && st.seq <= seq
		if st.hasArrDelay && st.arrReal == 0 {
			seen(st.arrDelay, before)
		}
		if st.hasDepDelay && st.depReal == 0 {
			seen(st.depDelay, before)
		}
	}
	switch {
	case hasLast:
		return last, true
	case hasFirst:
		return first, true
	case t.hasDelay:
		return t.delay, true
	}
	return 0, false
}

// train : le train du flux pour un trajet (date de départ du train = jour de la montée ou la veille,
// pour un train de nuit pris après minuit).
func (s *rtSnapshot) train(number string, boarding time.Time) *rtTrain {
	for _, d := range []time.Time{boarding, boarding.AddDate(0, 0, -1)} {
		if t := s.trains[rtKey(number, d.Format("2006-01-02"))]; t != nil {
			return t
		}
	}
	return nil
}

// annotate ajoute le temps réel à un trajet (horaires théoriques inchangés, champs en plus).
func (rt *Realtime) annotate(j *Journey) {
	found := false
	type legTimes struct {
		dep, arr time.Time // réel (ou théorique si inconnu)
		dead     bool      // train supprimé / arrêt non desservi
		known    bool
	}
	reals := make([]legTimes, len(j.Legs))
	for li := range j.Legs {
		leg := &j.Legs[li]
		if leg.Type != "train" {
			continue
		}
		dep, okD := parseFmt(leg.Departure)
		arr, okA := parseFmt(leg.Arrival)
		reals[li] = legTimes{dep: dep, arr: arr}
		if !okD || !okA {
			continue
		}
		t := rt.lookup(leg.Operator, leg.TrainNumber, dep)
		if t == nil {
			continue
		}
		lr := &LegRealtime{Status: "on_time", Messages: t.messages}
		for si := range leg.Stops {
			st := &leg.Stops[si]
			theoArr, hasArr := parseFmt(st.Arrival)
			theoDep, hasDep := parseFmt(st.Departure)
			theo := theoDep
			if !hasDep {
				theo = theoArr
			}
			var realArr, realDep int64
			seq := 0 // position de la gare dans le trajet (1 = départ), si le moteur la connaît
			if leg.BoardSeq > 0 {
				seq = leg.BoardSeq + si
			}
			r := t.find(st.ID, theo)
			if r == nil {
				r = t.bySeq(seq)
			}
			if r != nil {
				st.Skipped = r.skipped
				realArr, realDep = r.arrReal, r.depReal
				// retard sans heure (Eurostar) : appliqué à l'heure prévue
				if hasArr && realArr == 0 && r.hasArrDelay {
					realArr = theoArr.Unix() + r.arrDelay
				}
				if hasDep && realDep == 0 && r.hasDepDelay {
					realDep = theoDep.Unix() + r.depDelay
				}
			}
			st.Skipped = st.Skipped || t.cancelled
			// gare sans heure dans le flux : dernier retard connu du train
			if hasArr && realArr == 0 {
				if d, ok := t.delayAt(theoArr.Unix(), seq); ok {
					realArr = theoArr.Unix() + d
				}
			}
			if hasDep && realDep == 0 {
				if d, ok := t.delayAt(theoDep.Unix(), seq); ok {
					realDep = theoDep.Unix() + d
				}
			}
			// Avance (Renfe : -1, -2 min) : jamais montrée, un train ne part pas avant l'heure et le voyageur
			// ne doit pas se presser pour rien. Seuls les retards comptent.
			if hasArr && realArr != 0 && realArr < theoArr.Unix() {
				realArr = theoArr.Unix()
			}
			if hasDep && realDep != 0 && realDep < theoDep.Unix() {
				realDep = theoDep.Unix()
			}
			if hasArr && realArr != 0 {
				st.RealArrival = fmtTime(time.Unix(realArr, 0).In(theoArr.Location()))
			}
			if hasDep && realDep != 0 {
				st.RealDeparture = fmtTime(time.Unix(realDep, 0).In(theoDep.Location()))
			}
			if si == 0 && realDep != 0 {
				lr.Departure = fmtTime(time.Unix(realDep, 0).In(dep.Location()))
				lr.DelayDepartureMin = delayMin(realDep, dep)
				reals[li].dep = time.Unix(realDep, 0)
			}
			if si == len(leg.Stops)-1 && realArr != 0 {
				lr.Arrival = fmtTime(time.Unix(realArr, 0).In(arr.Location()))
				lr.DelayArrivalMin = delayMin(realArr, arr)
				reals[li].arr = time.Unix(realArr, 0)
			}
		}
		switch {
		case t.cancelled:
			lr.Status = "cancelled"
		case len(leg.Stops) > 0 && (leg.Stops[0].Skipped || leg.Stops[len(leg.Stops)-1].Skipped):
			lr.Status = "stop_skipped"
		case lr.DelayDepartureMin > 0 || lr.DelayArrivalMin > 0:
			lr.Status = "delayed"
		}
		reals[li].dead = lr.Status == "cancelled" || lr.Status == "stop_skipped"
		reals[li].known = true
		leg.Realtime = lr
		found = true
	}
	if !found {
		return
	}

	jr := &JourneyRealtime{Status: "on_time"}
	firstTrain, lastTrain := -1, -1
	for li, leg := range j.Legs {
		if leg.Type == "train" {
			if firstTrain < 0 {
				firstTrain = li
			}
			lastTrain = li
		}
	}
	// Correspondances : avec les retards, reste-t-il le temps minimal de changement ?
	for li := range j.Legs {
		leg := &j.Legs[li]
		if leg.Type != "transfer" || li == 0 || li+1 >= len(j.Legs) {
			continue
		}
		prev, next := reals[li-1], reals[li+1]
		if !prev.known && !next.known {
			continue
		}
		if next.dead || prev.dead || next.dep.Sub(prev.arr) < time.Duration(leg.MinMin)*time.Minute {
			leg.ConnectionAtRisk = true
		}
	}
	// état du trajet : le plus grave l'emporte
	rank := map[string]int{"on_time": 0, "delayed": 1, "connection_at_risk": 2, "disrupted": 3}
	worse := func(st string) {
		if rank[st] > rank[jr.Status] {
			jr.Status = st
		}
	}
	for li, leg := range j.Legs {
		switch {
		case leg.ConnectionAtRisk:
			worse("connection_at_risk")
		case leg.Realtime == nil:
		case reals[li].dead:
			worse("disrupted")
		case leg.Realtime.Status == "delayed":
			worse("delayed")
		}
	}
	if firstTrain >= 0 && j.Legs[firstTrain].Realtime != nil {
		jr.Departure = j.Legs[firstTrain].Realtime.Departure
		jr.DelayDepartureMin = j.Legs[firstTrain].Realtime.DelayDepartureMin
	}
	if lastTrain >= 0 && j.Legs[lastTrain].Realtime != nil {
		jr.Arrival = j.Legs[lastTrain].Realtime.Arrival
		jr.DelayArrivalMin = j.Legs[lastTrain].Realtime.DelayArrivalMin
	}
	j.Realtime = jr
}

// ---------------------------------------------------------------------------------------------------
// GET /realtime?trains=SNCF:6193:2026-11-06,NS:1550:2026-11-08 : état de trains enregistrés

type rtStopOut struct {
	Station          StopRef `json:"station"`
	ScheduledArrival string  `json:"scheduled_arrival,omitempty"`
	RealArrival      string  `json:"real_arrival,omitempty"`
	ScheduledDepart  string  `json:"scheduled_departure,omitempty"`
	RealDeparture    string  `json:"real_departure,omitempty"`
	DelayMin         int     `json:"delay_min"`
	Skipped          bool    `json:"skipped,omitempty"`
	Sequence         int     `json:"sequence,omitempty"` // position dans le trajet (Eurostar : arrêts sans gare ni heure)
}

type rtTrainOut struct {
	Operator    string      `json:"operator"`
	TrainNumber string      `json:"train_number"`
	Date        string      `json:"date"`
	Status      string      `json:"status"` // "unknown" | "on_time" | "delayed" | "cancelled"
	DelayMaxMin int         `json:"delay_max_min"`
	Messages    []string    `json:"messages,omitempty"`
	Stops       []rtStopOut `json:"stops,omitempty"`
}

func (s *Server) handleRealtime(w http.ResponseWriter, r *http.Request) {
	rt := s.app.rt
	if rt == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, apiError{Error: "realtime_disabled", Detail: "Temps réel désactivé (REALTIME=SNCF,NS,RENFE,EUROSTAR,TRENITALIA,PKP,IRISH_RAIL pour l'activer)"})
		return
	}
	n := s.e.Net
	byUIC := make(map[string]int32, len(n.StopID))
	for i, id := range n.StopID {
		byUIC[id] = int32(i)
	}
	ts := func(sec int64, loc *time.Location) string {
		if sec == 0 {
			return ""
		}
		return fmtTime(time.Unix(sec, 0).In(loc))
	}

	items := listParam(r, "trains")
	if len(items) > 30 {
		writeJSON(w, r, http.StatusBadRequest, apiError{Error: "too_many_trains", Detail: "30 trains au plus par demande"})
		return
	}
	// Trenitalia : trains demandés un par un avant de répondre (les autres compagnies sont déjà en mémoire).
	// Date seule : le train est demandé s'il part aujourd'hui, ou hier pour un train de nuit.
	var wants []rtWant
	now := time.Now().In(romeTZ())
	today, yesterday := now.Format("2006-01-02"), now.AddDate(0, 0, -1).Format("2006-01-02")
	for _, item := range items {
		if p := strings.Split(item, ":"); len(p) == 3 && (p[2] == today || p[2] == yesterday) {
			wants = append(wants, rtWant{op: p[0], number: p[1], boarding: now})
		}
	}
	rt.prefetch(wants, 5*time.Second)

	out := []rtTrainOut{}
	for _, item := range items {
		p := strings.Split(item, ":")
		if len(p) != 3 {
			writeJSON(w, r, http.StatusBadRequest, apiError{Error: "bad_trains", Detail: "Format attendu : OPERATEUR:NUMERO:AAAA-MM-JJ, séparés par des virgules"})
			return
		}
		res := rtTrainOut{Operator: p[0], TrainNumber: p[1], Date: p[2], Status: "unknown"}
		var t *rtTrain
		if d, err := time.Parse("2006-01-02", p[2]); err == nil {
			t = rt.lookup(p[0], p[1], d) // date de montée : train parti ce jour-là, ou la veille (train de nuit)
		}
		if t != nil {
			res.Status, res.Messages = "on_time", t.messages
			for _, st := range t.stops {
				o := rtStopOut{Skipped: st.skipped || t.cancelled}
				loc := parisTZ()
				if p, ok := byUIC[st.uic]; ok && st.uic != "" {
					o.Station, loc = s.stopRef(p), n.Locations[n.StopTZ[p]]
				} else if st.uic != "" {
					o.Station = StopRef{ID: "uic:" + st.uic, Name: st.uic}
				}
				// avance jamais montrée : heure réelle = heure prévue (cf. annotate)
				o.ScheduledArrival, o.RealArrival = ts(st.arrSched, loc), ts(max(st.arrReal, st.arrSched), loc)
				o.ScheduledDepart, o.RealDeparture = ts(st.depSched, loc), ts(max(st.depReal, st.depSched), loc)
				delays := []int64{st.arrReal - st.arrSched, st.depReal - st.depSched}
				if st.hasArrDelay && st.arrReal == 0 { // retard sans heure (Eurostar)
					delays = append(delays, st.arrDelay)
				}
				if st.hasDepDelay && st.depReal == 0 {
					delays = append(delays, st.depDelay)
				}
				for _, d := range delays {
					o.DelayMin = max(o.DelayMin, int(math.Round(float64(d)/60)))
				}
				o.Sequence = st.seq
				res.DelayMaxMin = max(res.DelayMaxMin, o.DelayMin)
				res.Stops = append(res.Stops, o)
			}
			if t.hasDelay {
				res.DelayMaxMin = max(res.DelayMaxMin, int(math.Round(float64(t.delay)/60)))
			}
			if t.cancelled {
				res.Status = "cancelled"
			} else if res.DelayMaxMin > 0 {
				res.Status = "delayed"
			}
		}
		out = append(out, res)
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"realtime": rt.status(), "trains": out})
}

// ---------------------------------------------------------------------------------------------------
// Lecture du format GTFS-RT (Protocol Buffers), sans dépendance : seuls les champs utiles sont lus.

var errPB = errors.New("flux GTFS-RT illisible")

// pbFields parcourt les champs d'un message : varint (v), 64/32 bits (v) ou bloc (data).
func pbFields(b []byte, fn func(field int, v uint64, data []byte) error) error {
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return errPB
		}
		b = b[n:]
		field := int(key >> 3)
		var err error
		switch key & 7 {
		case 0:
			v, n := binary.Uvarint(b)
			if n <= 0 {
				return errPB
			}
			b = b[n:]
			err = fn(field, v, nil)
		case 1:
			if len(b) < 8 {
				return errPB
			}
			err = fn(field, binary.LittleEndian.Uint64(b), nil)
			b = b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return errPB
			}
			err = fn(field, 0, b[n:n+int(l)])
			b = b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return errPB
			}
			err = fn(field, uint64(binary.LittleEndian.Uint32(b)), nil)
			b = b[4:]
		default:
			return errPB
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// FeedMessage { 1: header { 3: timestamp }, 2: entity[] }
func pbFeed(data []byte, entity func([]byte) error) (time.Time, error) {
	var ts uint64
	err := pbFields(data, func(f int, _ uint64, d []byte) error {
		switch f {
		case 1:
			return pbFields(d, func(f int, v uint64, _ []byte) error {
				if f == 3 {
					ts = v
				}
				return nil
			})
		case 2:
			return entity(d)
		}
		return nil
	})
	if err == nil && ts == 0 {
		err = errors.New("flux GTFS-RT sans horodatage")
	}
	return time.Unix(int64(ts), 0), err
}

// FeedEntity { 3: trip_update, 5: alert } -> message demandé
func pbEntity(d []byte, want int, fn func([]byte) error) error {
	return pbFields(d, func(f int, _ uint64, d []byte) error {
		if f == want {
			return fn(d)
		}
		return nil
	})
}

// StopTimeEvent { 1: delay (int32), 2: time (int64) } -> (prévue, réelle) quand l'heure est donnée, et le retard
// seul (hasDelay) quand le flux ne donne que lui (Eurostar).
func pbEvent(d []byte) (sched, real, delay int64, hasDelay bool, err error) {
	err = pbFields(d, func(f int, v uint64, _ []byte) error {
		switch f {
		case 1:
			delay, hasDelay = int64(int32(v)), true
		case 2:
			real = int64(v)
		}
		return nil
	})
	if real != 0 {
		sched = real - delay
	}
	return
}

// TripUpdate { 1: trip { 1: trip_id, 3: start_date, 4: schedule_relationship,
//
//	              1003: extension OVapi { 2: trip_short_name } },
//	2: stop_time_update[] { 1: stop_sequence, 2: arrival, 3: departure, 4: stop_id, 5: schedule_relationship },
//	5: delay (int32) }
func parseTripUpdates(data []byte, src rtSource) (time.Time, map[string]*rtTrain, error) {
	trains := map[string]*rtTrain{}
	seen, sample := 0, ""
	ts, err := pbFeed(data, func(e []byte) error {
		return pbEntity(e, 3, func(tu []byte) error {
			var tripID, startDate, number string
			var rel uint64
			t := &rtTrain{}
			err := pbFields(tu, func(f int, v uint64, d []byte) error {
				switch f {
				case 1:
					return pbFields(d, func(f int, v uint64, d []byte) error {
						switch f {
						case 1:
							tripID = string(d)
						case 3:
							startDate = string(d)
						case 4:
							rel = v
						case 1003: // OVapi : numéro commercial du train
							return pbFields(d, func(f int, _ uint64, d []byte) error {
								if f == 2 {
									number = string(d)
								}
								return nil
							})
						}
						return nil
					})
				case 2:
					var st rtStop
					err := pbFields(d, func(f int, v uint64, d []byte) error {
						var err error
						switch f {
						case 1:
							if src.seqMatch || src.keys != nil {
								st.seq = int(v)
							}
						case 2:
							st.arrSched, st.arrReal, st.arrDelay, st.hasArrDelay, err = pbEvent(d)
						case 3:
							st.depSched, st.depReal, st.depDelay, st.hasDepDelay, err = pbEvent(d)
						case 4:
							st.uic = src.uic(string(d))
						case 5:
							st.skipped = v == 1 // SKIPPED
						}
						return err
					})
					if err == nil {
						t.stops = append(t.stops, st)
					}
					return err
				case 5:
					t.delay, t.hasDelay = int64(int32(v)), true
				}
				return nil
			})
			if err != nil {
				return err
			}
			seen++
			if sample == "" {
				sample = tripID
			}
			t.cancelled = rel == 3 // CANCELED
			var nums []string
			date := isoDate(startDate)
			if src.keys != nil {
				nums = src.keys(tripID, startDate, t)
			} else {
				num, d, ok := src.key(tripID, startDate, number)
				if !ok || d == "" {
					return nil
				}
				nums, date = []string{num}, d
			}
			for _, num := range nums {
				key := rtKey(num, date)
				// Un même numéro peut revenir (train modifié, car, variantes Renfe) : on garde celui qui a le plus d'arrêts.
				if old := trains[key]; old == nil || len(t.stops) > len(old.stops) {
					trains[key] = t
				}
			}
			return nil
		})
	})
	// Aucun train reconnu dans un flux bien rempli : la compagnie a changé ses identifiants (la SNCF passe ses
	// sources en NeTEx / SIRI fin 2026). Signalé dans /health plutôt que de tout montrer « à l'heure ».
	if err == nil && seen >= 20 && len(trains) == 0 {
		err = fmt.Errorf("aucun des %d trains du flux n'est reconnu (identifiant %q) : format du flux changé ?", seen, sample)
	}
	return ts, trains, err
}

// Alert { 1: active_period[] { 1: start, 2: end }, 5: informed_entity[] { 4: trip { 1: trip_id } },
//
//	10: header_text, 11: description_text }   TranslatedString { 1: translation[] { 1: text, 2: language } }
func parseAlerts(data []byte, now int64, src rtSource) (map[string][]string, error) {
	out := map[string][]string{}
	text := func(d []byte) (string, error) {
		texts := map[string]string{}
		err := pbFields(d, func(f int, _ uint64, d []byte) error {
			if f != 1 {
				return nil
			}
			var txt, lang string
			err := pbFields(d, func(f int, _ uint64, d []byte) error {
				switch f {
				case 1:
					txt = string(d)
				case 2:
					lang = string(d)
				}
				return nil
			})
			texts[lang] = txt
			return err
		})
		t, ok := texts["fr"]
		if !ok {
			langs := make([]string, 0, len(texts))
			for l := range texts {
				langs = append(langs, l)
			}
			sort.Strings(langs)
			if len(langs) > 0 {
				t = texts[langs[0]]
			}
		}
		t = html.UnescapeString(reHTMLTag.ReplaceAllString(t, " "))
		return strings.TrimSpace(reSpaces.ReplaceAllString(t, " ")), err
	}
	_, err := pbFeed(data, func(e []byte) error {
		return pbEntity(e, 5, func(a []byte) error {
			var title, detail string
			var numbers []string
			periods, active := 0, false
			err := pbFields(a, func(f int, _ uint64, d []byte) error {
				var err error
				switch f {
				case 1:
					periods++
					var start, end int64
					err = pbFields(d, func(f int, v uint64, _ []byte) error {
						if f == 1 {
							start = int64(v)
						} else if f == 2 {
							end = int64(v)
						}
						return nil
					})
					if (start == 0 || start <= now) && (end == 0 || now <= end) {
						active = true
					}
				case 5:
					err = pbFields(d, func(f int, _ uint64, d []byte) error {
						if f != 4 {
							return nil
						}
						return pbFields(d, func(f int, _ uint64, d []byte) error {
							if f == 1 {
								// clé « numéro » (message valable tous les jours, SNCF) ou « numéro|date » (Eurostar)
								if num, date, ok := src.key(string(d), "", ""); ok && date != "" {
									numbers = append(numbers, rtKey(num, date))
								} else if ok {
									numbers = append(numbers, strings.TrimLeft(num, "0"))
								}
							}
							return nil
						})
					})
				case 10:
					title, err = text(d)
				case 11:
					detail, err = text(d)
				}
				return err
			})
			if err != nil || (periods > 0 && !active) {
				return err
			}
			msg := title
			if detail != "" && !strings.HasPrefix(detail, title) {
				msg = title + " — " + detail
			} else if detail != "" {
				msg = detail
			}
			if msg == "" {
				return nil
			}
			for _, num := range numbers {
				dup := false
				for _, m := range out[num] {
					dup = dup || m == msg
				}
				if !dup {
					out[num] = append(out[num], msg)
				}
			}
			return nil
		})
	})
	return out, err
}
