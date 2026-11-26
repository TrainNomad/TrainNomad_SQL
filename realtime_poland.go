package main

// Temps réel Pologne (PKP Intercity, PolRegio, Koleje Mazowieckie, Śląskie...) : flux GTFS-RT de mkuran.pl, tiré
// des données ouvertes du gestionnaire PKP PLK, sans clé, le même producteur que le GTFS polonais du réseau.
//
// Le flux ne donne ni numéro de train ni heure prévue : seulement trip_id, start_date et, par arrêt, sa position
// (stop_sequence) et l'heure réelle (ou estimée). Le GTFS du même producteur, rechargé une fois par jour, donne les
// numéros (commercial "406 Chopin" et numéro PLK) et l'heure prévue de chaque arrêt : retard = réelle - prévue.
// L'heure prévue est ramenée à la minute, comme dans le réseau (build_network.py), pour retrouver les gares par
// leur heure.
//
//   https://mkuran.pl/gtfs/polish_trains/updates.pb   (≈ 6 Mo, toutes les 2 min)
//   https://mkuran.pl/gtfs/polish_trains.zip          (≈ 35 Mo, une fois par jour : trips.txt et stop_times.txt)

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	plStaticURL = "https://mkuran.pl/gtfs/polish_trains.zip"
	plStaticTTL = 20 * time.Hour
	plRetry     = 30 * time.Minute // GTFS du jour indisponible : on garde l'ancien et on réessaie plus tard
)

// plOperators : agence du GTFS polonais (trip_id "PLK_IC_2026_..." ou "KM_900_5") -> compagnie du réseau
// (build_network.py, PL_AGENCY_OPERATOR). Le numéro seul ne suffit pas : l'EIP 5352 et un PolRegio « 5352 » roulent
// le même jour. RegioJet et Leo Express, aussi présents en Tchéquie, et les SKM urbaines sont laissés de côté.
var plOperators = map[string]string{
	"IC": "PKP", "PR": "POLREGIO", "KM": "KOLEJE_MAZOWIECKIE", "KS": "KOLEJE_SLASKIE", "KD": "KOLEJE_DOLNOSLASKIE",
	"KW": "KOLEJE_WIELKOPOLSKIE", "KML": "KOLEJE_MALOPOLSKIE", "LKA": "LKA", "AR": "ARRIVA_PL",
}

func plOperator(tripID string) string {
	p := strings.SplitN(tripID, "_", 3)
	if len(p) > 1 && p[0] == "PLK" {
		return plOperators[p[1]]
	}
	return plOperators[p[0]]
}

var (
	reLeadingDigits = regexp.MustCompile(`^\s*0*(\d+)`)
	reLastDigits    = regexp.MustCompile(`0*(\d+)\D*$`)
)

// plStop : heures prévues d'un arrêt (secondes depuis minuit du jour de service, -1 si absente)
type plStop struct {
	seq      int32
	arr, dep int32
}

type plTrip struct {
	numbers []string
	stops   []plStop // triés par seq
}

type plStatic struct {
	mu      sync.RWMutex
	trips   map[string]*plTrip
	loaded  time.Time
	tried   time.Time
	loading sync.Mutex
}

var plData plStatic

var warsawOnce sync.Once
var warsawLoc *time.Location

func warsawTZ() *time.Location {
	warsawOnce.Do(func() {
		var err error
		if warsawLoc, err = time.LoadLocation("Europe/Warsaw"); err != nil {
			warsawLoc = parisTZ() // même fuseau
		}
	})
	return warsawLoc
}

func init() {
	rtSources["PKP"] = rtSource{
		op:      "PKP",
		tripURL: "https://mkuran.pl/gtfs/polish_trains/updates.pb",
		aliases: []string{"POLREGIO", "KOLEJE_MAZOWIECKIE", "KOLEJE_SLASKIE", "KOLEJE_DOLNOSLASKIE",
			"KOLEJE_WIELKOPOLSKIE", "KOLEJE_MALOPOLSKIE", "LKA", "ARRIVA_PL"},
		// "EIP 5352" de PKP -> "PKP:5352"
		numKey: func(op, number string) string {
			return op + ":" + firstOr(reLastDigits.FindStringSubmatch(number), 1)
		},
		key:      func(string, string, string) (string, string, bool) { return "", "", false },
		keys:     plKeys,
		uic:      func(string) string { return "" },
		prepare:  plPrepare,
		minEvery: 2 * time.Minute,
	}
}

// plPrepare : (re)charge le GTFS polonais s'il date de plus de plStaticTTL. Une panne n'empêche pas le temps réel
// tant qu'un GTFS précédent est en mémoire.
func plPrepare(ctx context.Context, rt *Realtime) error {
	plData.mu.RLock()
	loaded, tried, have := plData.loaded, plData.tried, plData.trips != nil
	plData.mu.RUnlock()
	if have && (time.Since(loaded) < plStaticTTL || time.Since(tried) < plRetry) {
		return nil
	}
	plData.loading.Lock()
	defer plData.loading.Unlock()
	// le téléchargement (35 Mo) a son propre délai, plus long que celui d'une actualisation
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	start := time.Now()
	data, err := rt.downloadMax(ctx, plStaticURL, 128<<20)
	var trips map[string]*plTrip
	if err == nil {
		trips, err = parsePLStatic(data)
	}
	plData.mu.Lock()
	defer plData.mu.Unlock()
	plData.tried = time.Now()
	if err != nil {
		if have {
			log.Printf("temps réel PKP : GTFS du jour indisponible (%v), on garde celui du %s", err, plData.loaded.Format("02/01 15:04"))
			return nil
		}
		return fmt.Errorf("GTFS polonais : %w", err)
	}
	plData.trips, plData.loaded = trips, time.Now()
	log.Printf("temps réel PKP : GTFS chargé (%d trajets, %s)", len(trips), time.Since(start).Round(time.Second))
	return nil
}

// parsePLStatic : trips.txt (numéros) et stop_times.txt (heures prévues) du GTFS mkuran.
func parsePLStatic(data []byte) (map[string]*plTrip, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	open := func(name string) (*csv.Reader, io.Closer, map[string]int, error) {
		for _, f := range zr.File {
			if f.Name != name {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, nil, nil, err
			}
			r := csv.NewReader(rc)
			r.ReuseRecord = true
			r.FieldsPerRecord = -1
			head, err := r.Read()
			if err != nil {
				rc.Close()
				return nil, nil, nil, err
			}
			cols := map[string]int{}
			for i, h := range head {
				cols[strings.TrimPrefix(h, "\uFEFF")] = i
			}
			return r, rc, cols, nil
		}
		return nil, nil, nil, fmt.Errorf("%s absent", name)
	}
	get := func(rec []string, cols map[string]int, name string) string {
		if i, ok := cols[name]; ok && i < len(rec) {
			return rec[i]
		}
		return ""
	}

	trips := map[string]*plTrip{}
	r, c, cols, err := open("trips.txt")
	if err != nil {
		return nil, err
	}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			c.Close()
			return nil, err
		}
		// numéro commercial ("406 Chopin" -> 406) et numéro PLK (41010) : le réseau affiche le premier, à défaut le
		// second (POLAND/ingest_pl_gtfs.py)
		id := get(rec, cols, "trip_id")
		op := plOperator(id)
		if op == "" {
			continue
		}
		var nums []string
		for _, col := range []string{"trip_short_name", "plk_train_number"} {
			if n := firstOr(reLeadingDigits.FindStringSubmatch(get(rec, cols, col)), 1); n != "" && n != "0" && (len(nums) == 0 || nums[0] != op+":"+n) {
				nums = append(nums, op+":"+n)
			}
		}
		if len(nums) > 0 {
			trips[strings.Clone(id)] = &plTrip{numbers: nums}
		}
	}
	c.Close()

	r, c, cols, err = open("stop_times.txt")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	secs := func(s string) int32 {
		p := strings.Split(s, ":")
		if len(p) != 3 {
			return -1
		}
		h, e1 := strconv.Atoi(p[0])
		m, e2 := strconv.Atoi(p[1])
		sec, e3 := strconv.Atoi(p[2])
		if e1 != nil || e2 != nil || e3 != nil {
			return -1
		}
		return int32(h*3600 + m*60 + sec)
	}
	var last *plTrip
	lastID := ""
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		id := get(rec, cols, "trip_id")
		if id != lastID {
			lastID = strings.Clone(id)
			last = trips[id]
		}
		if last == nil {
			continue
		}
		seq, err := strconv.Atoi(get(rec, cols, "stop_sequence"))
		if err != nil {
			continue
		}
		last.stops = append(last.stops, plStop{seq: int32(seq), arr: secs(get(rec, cols, "arrival_time")), dep: secs(get(rec, cols, "departure_time"))})
	}
	for _, t := range trips {
		for i := 1; i < len(t.stops); i++ { // déjà triés en pratique ; tri par insertion sinon
			for j := i; j > 0 && t.stops[j].seq < t.stops[j-1].seq; j-- {
				t.stops[j], t.stops[j-1] = t.stops[j-1], t.stops[j]
			}
		}
	}
	if len(trips) == 0 {
		return nil, errors.New("aucun trajet")
	}
	return trips, nil
}

// plKeys : complète un train du flux (heures prévues, retards) et renvoie ses numéros ; aucun si le trajet est
// absent du GTFS chargé (on ne saurait pas calculer son retard).
func plKeys(tripID, startDate string, t *rtTrain) []string {
	plData.mu.RLock()
	trip := plData.trips[tripID]
	plData.mu.RUnlock()
	if trip == nil || len(startDate) != 8 {
		return nil
	}
	day, err := time.ParseInLocation("20060102", startDate, warsawTZ())
	if err != nil {
		return nil
	}
	// GTFS : heures comptées depuis « midi moins 12 h » du jour de service (minuit, sauf jours de changement d'heure)
	base := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, warsawTZ()).Unix() - 12*3600
	kept := t.stops[:0]
	for _, st := range t.stops {
		i := plFind(trip.stops, int32(st.seq))
		st.seq = 0 // positions du flux polonais, pas celles du réseau
		if i < 0 {
			continue // détour : arrêt hors horaire prévu
		}
		ps := trip.stops[i]
		fix := func(real *int64, sched *int64, plan int32) {
			if *real == 0 || plan < 0 {
				*real, *sched = 0, 0
				return
			}
			exact := base + int64(plan)
			*sched = base + int64(plan)/60*60 // à la minute, comme le réseau
			*real = *sched + (*real - exact)
		}
		fix(&st.arrReal, &st.arrSched, ps.arr)
		fix(&st.depReal, &st.depSched, ps.dep)
		if st.arrSched == 0 && st.depSched == 0 && !st.skipped {
			continue
		}
		if st.skipped { // arrêt supprimé sans heure : on garde l'heure prévue pour retrouver la gare
			if st.arrSched == 0 && ps.arr >= 0 {
				st.arrSched = base + int64(ps.arr)/60*60
			}
			if st.depSched == 0 && ps.dep >= 0 {
				st.depSched = base + int64(ps.dep)/60*60
			}
		}
		kept = append(kept, st)
	}
	t.stops = kept
	return trip.numbers
}

func plFind(stops []plStop, seq int32) int {
	lo, hi := 0, len(stops)
	for lo < hi {
		m := (lo + hi) / 2
		if stops[m].seq < seq {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo < len(stops) && stops[lo].seq == seq {
		return lo
	}
	return -1
}
