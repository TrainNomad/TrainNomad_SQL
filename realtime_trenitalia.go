package main

// Temps réel Trenitalia (Frecciarossa, Intercity, régionaux) : ViaggiaTreno, le service d'info trafic de
// Trenitalia / RFI. Contrairement aux flux GTFS-RT (un fichier avec tous les trains), il répond train par train :
// on n'interroge donc que les trains utiles (trajets de /search qui partent dans les 2 h ou roulent, trains de
// /realtime du jour), en parallèle et avec un délai maximal, et chaque réponse est gardée en cache.
//
// Service sans conditions d'utilisation publiées, utilisé par de nombreuses applications : s'il ne répond plus,
// les trains Trenitalia gardent simplement leur horaire théorique.
//
//   cercaNumeroTrenoTrenoAutocomplete/9519 → "9519 - TORINO PORTA NUOVA - 10/11/26|9519-S00219-1794265200000"
//   andamentoTreno/S00219/9519/1794265200000 → arrêts (heures prévues / réelles en ms), retard, suppression
// Les codes de gare "S01700" sont les codes UIC italiens : 83 + 01700 = 8301700 (Milano Centrale), comme le réseau.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	vtBase       = "http://www.viaggiatreno.it/infomobilita/resteasy/viaggiatreno/"
	vtTTL        = 60 * time.Second // réponse d'un train gardée 1 min
	vtMissTTL    = 10 * time.Minute // train inconnu de ViaggiaTreno (pas encore publié, autre jour)
	vtErrTTL     = 2 * time.Minute  // panne : on ne réessaie pas à chaque recherche
	vtParallel   = 4                // requêtes simultanées au plus
	vtWaitSearch = 2500 * time.Millisecond
)

var romeOnce sync.Once
var romeLoc *time.Location

func romeTZ() *time.Location {
	romeOnce.Do(func() {
		var err error
		if romeLoc, err = time.LoadLocation("Europe/Rome"); err != nil {
			romeLoc = parisTZ() // même fuseau
		}
	})
	return romeLoc
}

type vtEntry struct {
	train   *rtTrain
	fetched time.Time
}

// vtAsk : dernière demande pour un train et une date de montée (évite de redemander trop souvent)
type vtAsk struct {
	at  time.Time
	ttl time.Duration
}

// onDemandFetchers : compagnies interrogées train par train et la fonction qui demande un numéro (circulations
// parties à l'une des dates AAAA-MM-JJ, par rtKey)
var onDemandFetchers = map[string]func(ctx context.Context, od *rtOnDemand, number string, days []string) (map[string]*rtTrain, error){
	"TRENITALIA": func(ctx context.Context, od *rtOnDemand, number string, days []string) (map[string]*rtTrain, error) {
		return od.download(ctx, number, days)
	},
}

// rtOnDemand : compagnie interrogée train par train (Trenitalia, Irish Rail).
type rtOnDemand struct {
	op      string
	rt      *Realtime
	sem     chan struct{}
	fetcher func(ctx context.Context, od *rtOnDemand, number string, days []string) (map[string]*rtTrain, error)

	mu        sync.Mutex
	cache     map[string]*vtEntry // rtKey(numéro, date de départ du train)
	asked     map[string]vtAsk    // rtKey(numéro, date de montée)
	inflight  map[string]chan struct{}
	lastCheck time.Time
	lastError string
	requests  int // requêtes envoyées depuis le démarrage
}

func newOnDemand(op string, rt *Realtime) *rtOnDemand {
	return &rtOnDemand{op: op, rt: rt, fetcher: onDemandFetchers[op], sem: make(chan struct{}, vtParallel), cache: map[string]*vtEntry{}, asked: map[string]vtAsk{}, inflight: map[string]chan struct{}{}}
}

// cached : le train en cache (départ du train le jour de la montée ou la veille), sans requête.
func (od *rtOnDemand) cached(number string, boarding time.Time) *rtTrain {
	od.mu.Lock()
	defer od.mu.Unlock()
	for _, d := range []time.Time{boarding, boarding.AddDate(0, 0, -1)} {
		if e := od.cache[rtKey(number, d.Format("2006-01-02"))]; e != nil && time.Since(e.fetched) < 5*time.Minute {
			return e.train
		}
	}
	return nil
}

// wanted : le train vaut-il une requête ? Seulement autour de son passage (ViaggiaTreno ne connaît que les
// trains du jour) : départ dans moins de 2 h, ou parti il y a moins de 12 h.
func vtWanted(boarding time.Time, now time.Time) bool {
	return boarding.Before(now.Add(2*time.Hour)) && boarding.After(now.Add(-12*time.Hour))
}

// fetchAll : interroge (ou rafraîchit) les trains demandés, en parallèle, jusqu'à la fin du contexte.
// wants : numéro → date de montée.
func (od *rtOnDemand) fetchAll(ctx context.Context, wants map[string]time.Time) {
	var wg sync.WaitGroup
	for num, day := range wants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			od.fetch(ctx, num, day)
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done(): // les requêtes en cours finissent en arrière-plan et remplissent le cache
	}
}

// fetch : un train, pour sa date de montée (train parti ce jour-là, ou la veille pour un train de nuit).
func (od *rtOnDemand) fetch(ctx context.Context, number string, boarding time.Time) {
	key := rtKey(number, boarding.Format("2006-01-02"))
	od.mu.Lock()
	if a, ok := od.asked[key]; ok && time.Since(a.at) < a.ttl {
		od.mu.Unlock()
		return
	}
	if wait, ok := od.inflight[key]; ok { // déjà demandé par une autre recherche
		od.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		return
	}
	wait := make(chan struct{})
	od.inflight[key] = wait
	od.mu.Unlock()

	// la requête continue même si la recherche n'attend plus : la réponse servira à la suivante
	go func() {
		defer close(wait)
		reqCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		days := []string{boarding.Format("2006-01-02"), boarding.AddDate(0, 0, -1).Format("2006-01-02")}
		od.sem <- struct{}{}
		trains, err := od.fetcher(reqCtx, od, number, days)
		<-od.sem
		now := time.Now()
		od.mu.Lock()
		defer od.mu.Unlock()
		delete(od.inflight, key)
		od.lastCheck = now
		for k, e := range od.cache { // ménage
			if now.Sub(e.fetched) > 24*time.Hour {
				delete(od.cache, k)
			}
		}
		for k, a := range od.asked {
			if now.Sub(a.at) > a.ttl {
				delete(od.asked, k)
			}
		}
		if err != nil {
			if od.lastError == "" {
				log.Printf("temps réel %s indisponible : %v", od.op, err)
			}
			od.lastError = err.Error()
			od.asked[key] = vtAsk{at: now, ttl: vtErrTTL}
			return
		}
		if od.lastError != "" {
			log.Printf("temps réel %s rétabli", od.op)
		}
		od.lastError = ""
		for k, t := range trains {
			od.cache[k] = &vtEntry{train: t, fetched: now}
		}
		ttl := vtMissTTL // train pas (encore) connu de ViaggiaTreno
		if len(trains) > 0 {
			ttl = vtTTL
		}
		od.asked[key] = vtAsk{at: now, ttl: ttl}
	}()
	select {
	case <-wait:
	case <-ctx.Done():
	}
}

func (od *rtOnDemand) get(ctx context.Context, path string) ([]byte, error) {
	return od.getURL(ctx, vtBase+path)
}

func (od *rtOnDemand) getURL(ctx context.Context, url string) ([]byte, error) {
	od.mu.Lock()
	od.requests++
	od.mu.Unlock()
	return od.rt.download(ctx, url)
}

// download : les circulations d'un numéro parties à l'une de ces dates (AAAA-MM-JJ), par rtKey.
func (od *rtOnDemand) download(ctx context.Context, number string, days []string) (map[string]*rtTrain, error) {
	list, err := od.get(ctx, "cercaNumeroTrenoTrenoAutocomplete/"+number)
	if err != nil {
		return nil, err
	}
	out := map[string]*rtTrain{}
	sc := bufio.NewScanner(bytes.NewReader(list))
	for sc.Scan() {
		// "9519 - TORINO PORTA NUOVA - 10/11/26|9519-S00219-1794265200000"
		_, ref, ok := strings.Cut(strings.TrimSpace(sc.Text()), "|")
		p := strings.Split(ref, "-")
		if !ok || len(p) != 3 || strings.TrimLeft(p[0], "0") != strings.TrimLeft(number, "0") {
			continue
		}
		var ms int64
		if _, err := fmt.Sscan(p[2], &ms); err != nil || !slices.Contains(days, time.UnixMilli(ms).In(romeTZ()).Format("2006-01-02")) {
			continue // autre jour
		}
		data, err := od.get(ctx, fmt.Sprintf("andamentoTreno/%s/%s/%s", p[1], p[0], p[2]))
		if err != nil {
			return nil, err
		}
		date, t, err := parseViaggiaTreno(data)
		if err != nil {
			return nil, err
		}
		if t != nil {
			out[rtKey(number, date)] = t
		}
	}
	return out, nil
}

type vtStop struct {
	ID             string `json:"id"` // "S01700"
	ArrSched       int64  `json:"arrivo_teorico"`
	DepSched       int64  `json:"partenza_teorica"`
	ArrReal        int64  `json:"arrivoReale"`
	DepReal        int64  `json:"partenzaReale"`
	ActualStopType int    `json:"actualFermataType"` // 0 pas encore, 1 desservie, 2 ajoutée, 3 supprimée
}

type vtTrain struct {
	DepartureDate int64    `json:"dataPartenzaTreno"` // minuit (heure italienne) du jour de départ, en ms
	Delay         int      `json:"ritardo"`           // retard actuel (min)
	Measure       int      `json:"provvedimento"`     // 1 : train supprimé
	Running       bool     `json:"circolante"`
	NotStarted    bool     `json:"nonPartito"`
	Stops         []vtStop `json:"fermate"`
}

// parseViaggiaTreno : date de départ du train (AAAA-MM-JJ) et train au format commun (heures en s Unix).
// Arrêts passés : heures réelles ; arrêts à venir : heure prévue + retard actuel du train.
func parseViaggiaTreno(data []byte) (string, *rtTrain, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return "", nil, nil // train inconnu
	}
	var v vtTrain
	if err := json.Unmarshal(data, &v); err != nil {
		return "", nil, fmt.Errorf("réponse ViaggiaTreno illisible : %w", err)
	}
	if v.DepartureDate == 0 || len(v.Stops) == 0 {
		return "", nil, nil
	}
	date := time.UnixMilli(v.DepartureDate).In(romeTZ()).Format("2006-01-02")
	t := &rtTrain{cancelled: v.Measure == 1}
	ahead := int64(max(v.Delay, 0)) * 60 // retard appliqué aux arrêts à venir
	if v.NotStarted && !v.Running {
		ahead = 0 // pas encore parti : rien ne permet de prévoir un retard
	}
	// heures à la minute (ViaggiaTreno donne les secondes : 40 s de décalage ne sont pas un retard)
	sec := func(ms int64) int64 {
		if ms <= 0 {
			return 0
		}
		return ms / 60000 * 60
	}
	for _, s := range v.Stops {
		st := rtStop{arrSched: sec(s.ArrSched), depSched: sec(s.DepSched), arrReal: sec(s.ArrReal), depReal: sec(s.DepReal), skipped: s.ActualStopType == 3}
		if len(s.ID) == 6 && s.ID[0] == 'S' {
			st.uic = "83" + s.ID[1:]
		}
		if st.arrSched != 0 && st.arrReal == 0 && !st.skipped {
			st.arrReal = st.arrSched + ahead
		}
		if st.depSched != 0 && st.depReal == 0 && !st.skipped {
			st.depReal = st.depSched + ahead
		}
		t.stops = append(t.stops, st)
	}
	return date, t, nil
}

func (od *rtOnDemand) status() map[string]any {
	od.mu.Lock()
	defer od.mu.Unlock()
	st := map[string]any{"mode": "à la demande", "requests": od.requests}
	n := 0
	for _, e := range od.cache {
		if time.Since(e.fetched) < 5*time.Minute {
			n++
		}
	}
	st["trains"] = n
	st["fresh"] = od.lastError == ""
	if !od.lastCheck.IsZero() {
		st["last_check"] = fmtTime(od.lastCheck.In(parisTZ()))
	}
	if od.lastError != "" {
		st["error"] = od.lastError
	}
	return st
}

// ---------------------------------------------------------------------------------------------------
// Préchargement avant de répondre (les compagnies à flux complet n'en ont pas besoin)

type rtWant struct {
	op, number string
	boarding   time.Time
}

// prefetch : interroge les compagnies « à la demande » pour ces trains, en attendant au plus `wait`.
func (rt *Realtime) prefetch(wants []rtWant, wait time.Duration) {
	if rt == nil || len(rt.onDemand) == 0 {
		return
	}
	byOp := map[string]map[string]time.Time{}
	now := time.Now()
	for _, w := range wants {
		if rt.onDemand[w.op] == nil || w.number == "" || !vtWanted(w.boarding, now) {
			continue
		}
		if byOp[w.op] == nil {
			byOp[w.op] = map[string]time.Time{}
		}
		byOp[w.op][w.number] = w.boarding
	}
	if len(byOp) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var wg sync.WaitGroup
	for op, m := range byOp {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rt.onDemand[op].fetchAll(ctx, m)
		}()
	}
	wg.Wait()
}

// journeyWants : les trains des trajets, pour prefetch.
func journeyWants(js []Journey) []rtWant {
	var out []rtWant
	for _, j := range js {
		for _, l := range j.Legs {
			if l.Type != "train" {
				continue
			}
			if dep, ok := parseFmt(l.Departure); ok {
				out = append(out, rtWant{op: l.Operator, number: l.TrainNumber, boarding: dep})
			}
		}
	}
	return out
}
