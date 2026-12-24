package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
)

type Engine struct {
	Net    *Network
	Places *PlaceIndex
	tables *tableCache

	// fastTypes : types de train à grande vitesse / réservation obligatoire (index Meta.Types).
	// En attendant les prix, « sans grande vitesse » sert de critère de Pareto : un trajet TER ou
	// Intercités n'est jamais écarté au profit d'un TGV plus rapide (souvent bien plus cher).
	fastTypes []bool
	hasFast   bool
	slowLB    *lbGraph // minorants sans grande vitesse (passe « variantes »)

	// busTypes : cars longue distance (FlixBus), écartés sauf demande expresse (include_bus=1). Les bus de
	// remplacement d'un train (« Bus », « Trenitalia Bus »...) n'en font pas partie : ils restent permis.
	busTypes []bool
	hasBus   bool

	exploreMu    sync.Mutex
	exploreCache map[string][]Destination
	exploreOrder []string
}

// fastTypeNames : noms de Meta.Types considérés comme grande vitesse (types de gtfs/build_network.py,
// préfixés par la compagnie ; les anciens noms sans préfixe restent pour les réseaux déjà compilés).
// « SNCF OUIGO Train Classique » n'y figure pas : train lent et bon marché, à ne pas écarter.
var fastTypeNames = map[string]bool{
	"SNCF TGV INOUI": true, "SNCF OUIGO": true, "SNCF TGV Lyria": true,
	"Renfe AVE": true, "Renfe AVE International": true, "Renfe Avlo": true, "Renfe Alvia": true,
	"Renfe Avant": true, "Renfe Avant Exprés": true, "Renfe Euromed": true,
	"Trenitalia Frecciarossa": true, "Trenitalia Frecciargento": true, "Trenitalia Frecciabianca": true,
	"Italo Train": true, "CP Alfa Pendular": true, "SBB TGV Thalys": true, "SBB RailJet": true,
	"TGV INOUI": true, "OUIGO": true, "TGV Lyria": true, "TGV Thalys": true, "ICE": true, "Eurostar": true,
	"AVE": true, "AVE International": true, "Avlo": true, "Alvia": true, "Avant": true, "Avant Exprés": true,
	"Euromed": true, "Ouigo España": true, "Frecciarossa": true, "Frecciargento": true, "Frecciabianca": true,
	"Italo": true, "Alfa Pendular": true, "RailJet": true, "SNCB ICE": true, "DB SNCF en coopération": true,
	"DB ICE": true, "NS ICE": true, "ÖBB ICE": true, "SBB ICE": true,
	"ÖBB Railjet": true, "ČD Railjet": true, "MÁV Railjet": true, "DSB Railjet": true, "ZSSK Railjet": true,
}

// busTypeNames : types des cars longue distance (gtfs/build_network.py, trip_labels).
var busTypeNames = map[string]bool{"FlixBus": true, "PACO": true, "ALSA": true, "ZOU! Express": true, "Cars Région Express": true, "National Express": true, "Scottish Citylink": true, "Ember": true,
	"Bus Éireann": true, "Aircoach": true, "Irish Citylink": true, "Dublin Coach": true, "JJ Kavanagh": true, "Wexford Bus": true, "Lux Express": true, "GoBus": true, "Estonian Lines": true, "NOR-WAY": true, "Vy Buss": true, "Vy Bus4You": true, "Arriva Slovenija": true, "Nomago": true, "AP Murska Sobota": true,
	"Y-Buss": true, "Masexpressen": true, "Bergkvara": true, "Västervik Express": true, "Silverlinjen": true, "Kombardo Expressen": true, "Härjedalingen": true, "Cotral": true, "ARST Car": true, "Cars Calabre": true, "Galeb": true, "Livno-Bus": true, "RegioJet Bus": true, "BusLine": true, "Arriva Bus": true, "United Buses": true, "Trado-Bus": true, "SAD Prešov": true, "SAD Humenné": true, "SAD Zvolen": true, "Arriva Michalovce": true, "PlusBus": true,
	"BreizhGo Car": true, "Aléop Car": true, "NOMAD Car": true, "Rémi Car": true, "Mobigo Car": true, "liO Car": true, "Fluo Car": true, "ZOU! Proximité": true, "Cars Région Auvergne-Rhône-Alpes": true, "Cars Région Nouvelle-Aquitaine": true, "Cars Hauts-de-France": true, "Guingamp-Paimpol Mobilité": true, "Via Strada": true}

// withoutBus : exclude augmenté des cars longue distance (nil si rien n'est exclu).
func (e *Engine) withoutBus(exclude []bool) []bool {
	if !e.hasBus {
		return exclude
	}
	out := make([]bool, len(e.busTypes))
	for i := range out {
		out[i] = e.busTypes[i] || (exclude != nil && exclude[i])
	}
	return out
}

// isBusStop : arrêt de car (référentiel « arret_car »), sans train.
// onlyBus : types à exclure pour ne garder que les bus (onglet Bus du site).
func (e *Engine) onlyBus() []bool {
	out := make([]bool, len(e.busTypes))
	for i, b := range e.busTypes {
		out[i] = !b
	}
	return out
}

func (n *Network) isBusStop(s int32) bool {
	return int(s) < len(n.StopKind) && n.StopKind[s] == 2
}

func NewEngine(n *Network) *Engine {
	e := &Engine{
		Net:          n,
		Places:       NewPlaceIndex(n),
		tables:       newTableCache(n, dayCacheSize),
		exploreCache: map[string][]Destination{},
		fastTypes:    make([]bool, len(n.Meta.Types)),
		busTypes:     make([]bool, len(n.Meta.Types)),
	}
	for i, t := range n.Meta.Types {
		if fastTypeNames[t] {
			e.fastTypes[i], e.hasFast = true, true
		}
		if busTypeNames[t] {
			e.busTypes[i], e.hasBus = true, true
		}
	}
	if e.hasFast {
		e.slowLB = n.newLBGraph(e.fastTypes)
	}
	return e
}

// Durée maximale d'un trajet explorée par le moteur (MAX_JOURNEY_HOURS, 36 h par défaut). Au-delà de 36 h,
// les journées dépliées couvrent un jour de plus (daysAfter) : plus de mémoire et des recherches plus longues.
var maxJourneyMinutes int32 = 36 * 60

// maxTransferWait : au-delà de cette attente en correspondance, le trajet comporte une nuit passée en
// gare. Il n'est alors jamais préféré à un trajet sans (pareto), mais reste proposé à côté. Un train
// de nuit direct n'a pas d'attente et n'est donc jamais concerné.
const maxTransferWait = 5 * 60

// Search renvoie les trajets Pareto-optimaux (départ, arrivée, correspondances, grande vitesse ou non)
// partant après tStart. Les départs sont calculés par tranches successives (6 h, 6 h, 12 h) jusqu'à
// obtenir `limit` trajets ; chaque tranche n'est calculée qu'une fois.
//
// variants : pour chaque tranche contenant un trajet à grande vitesse, un second calcul sans
// grande vitesse propose l'alternative TER / Intercités (ex. Vitré → Laval → Le Mans → Paris).
func (e *Engine) Search(from, to *Place, day int, tStart int32, limit, maxTransfers int, variants bool) []rawJourney {
	return e.SearchTypes(from, to, day, tStart, limit, maxTransfers, variants, nil, false)
}

// SearchTypes : comme Search, sans emprunter les types de train marqués dans exclude (index Meta.Types,
// nil = tous autorisés). noBus : sans car longue distance (FlixBus). Les minorants restent ceux du réseau
// complet : moins serrés, toujours valides.
func (e *Engine) SearchTypes(from, to *Place, day int, tStart int32, limit, maxTransfers int, variants bool, exclude []bool, noBus bool) []rawJourney {
	dt := e.tables.get(day)
	lb := e.Net.lowerBounds(to.stops)
	var slowLB []int32 // calculé au premier besoin
	variants = variants && e.hasFast && exclude == nil
	slowExclude := e.fastTypes
	if noBus {
		exclude, slowExclude = e.withoutBus(exclude), e.withoutBus(e.fastTypes)
	}
	var all []rawJourney
	seen := map[string]bool{}
	run := func(t0, t1 int32, lb []int32, exclude []bool) (fast bool) {
		if t1 <= t0 || minAt(lb, from.stops) == inf {
			return false
		}
		runRaptor(e.Net, dt, &rangeQuery{
			origins:     from.stops,
			targets:     to.stops,
			tStart:      t0,
			tEnd:        t1,
			maxRounds:   maxTransfers + 1,
			maxDuration: maxJourneyMinutes,
			lb:          lb,
			exclude:     exclude,
			onJourney: func(j rawJourney) {
				j.longWait = e.longestWait(dt, j) > maxTransferWait
				j.fast = variants && e.isFast(dt, j)
				fast = fast || j.fast
				if sig := e.signature(dt, j); !seen[sig] {
					seen[sig] = true
					all = append(all, j)
				}
			},
		})
		return fast
	}
	runSlow := func(t0, t1 int32) {
		if slowLB == nil {
			slowLB = e.Net.boundsOn(e.slowLB, to.stops)
		}
		run(t0, t1, slowLB, slowExclude)
	}
	var out []rawJourney
	tEnd := tStart
	for _, width := range []int32{6 * 60, 6 * 60, 12 * 60} {
		if run(tEnd, tEnd+width, lb, exclude) && variants {
			runSlow(tEnd, tEnd+width)
		}
		tEnd += width
		out = selectJourneys(all, tEnd)
		if len(out) >= limit {
			break
		}
	}

	// Un trajet n'est écarté que si un autre part plus tard et arrive plus tôt. Les départs situés
	// après la fenêtre servent donc uniquement à éliminer, par exemple, 30 h de correspondances
	// alors que le TGV direct du lendemain arrive à la même heure. Un tel départ doit précéder
	// l'arrivée à dominer d'au moins le minorant du trajet : inutile de calculer au-delà.
	lastArr, lastSlowArr := int32(0), int32(0)
	for _, j := range out {
		lastArr = max(lastArr, j.arr)
		if variants && !j.fast {
			lastSlowArr = max(lastSlowArr, j.arr)
		}
	}
	grew := false
	if end := lastArr - minAt(lb, from.stops); end > tEnd {
		run(tEnd, end, lb, exclude)
		grew = true
	}
	if lastSlowArr > 0 {
		if slowLB == nil {
			slowLB = e.Net.boundsOn(e.slowLB, to.stops)
		}
		if end := lastSlowArr - minAt(slowLB, from.stops); end > tEnd {
			runSlow(tEnd, end)
			grew = true
		}
	}
	if grew {
		out = selectJourneys(all, tEnd)
	}
	return out
}

// SearchEachBus : onglet Bus quand le réseau compte plusieurs compagnies de cars (FlixBus, PACO). Une seule
// recherche ne garde que les trajets qu'aucun autre ne bat (parti plus tard, arrivé plus tôt) : un PACO Lille
// 08:00 -> Paris 11:30 disparaissait derrière un FlixBus 08:10 -> 10:25. Comme un comparateur, chaque compagnie
// est cherchée seule et les résultats sont réunis par heure de départ (un trajet en double n'est gardé qu'une fois).
func (e *Engine) SearchEachBus(from, to *Place, day int, tStart int32, limit, maxTransfers int) []rawJourney {
	var types []int
	for i, b := range e.busTypes {
		if b {
			types = append(types, i)
		}
	}
	if len(types) < 2 {
		return e.SearchTypes(from, to, day, tStart, limit, maxTransfers, false, e.onlyBus(), false)
	}
	dt := e.tables.get(day)
	seen := map[string]bool{}
	var all []rawJourney
	for _, keep := range types {
		exclude := make([]bool, len(e.busTypes))
		for i := range exclude {
			exclude[i] = i != keep
		}
		for _, j := range e.SearchTypes(from, to, day, tStart, limit, maxTransfers, false, exclude, false) {
			if sig := e.signature(dt, j); !seen[sig] {
				seen[sig] = true
				all = append(all, j)
			}
		}
	}
	slices.SortStableFunc(all, func(a, b rawJourney) int {
		if a.dep != b.dep {
			return int(a.dep - b.dep)
		}
		return int(a.arr - b.arr)
	})
	return all
}

// excludeAllBut : types interdits quand seuls ceux nommés sont autorisés (aucun nom : nil, tout est permis).
func (e *Engine) excludeAllBut(allowed []string) []bool {
	if len(allowed) == 0 {
		return nil
	}
	exclude := make([]bool, len(e.Net.Meta.Types))
	for i, t := range e.Net.Meta.Types {
		exclude[i] = !slices.Contains(allowed, t)
	}
	return exclude
}

type TrainTypeInfo struct {
	Name      string `json:"name"`
	HighSpeed bool   `json:"high_speed"`
}

// trainTypesBetween : types de train desservant à la fois le départ et l'arrivée (tous jours confondus),
// proposés comme filtres même quand les trajets affichés ne les empruntent pas (TER entre deux villes TGV).
func (e *Engine) trainTypesBetween(from, to *Place, noBus bool) []TrainTypeInfo {
	n := e.Net
	at := func(p *Place) []bool {
		seen := make([]bool, len(n.Meta.Types))
		for _, s := range p.stops {
			for k := n.StopRouteOff[s]; k < n.StopRouteOff[s+1]; k++ {
				r := n.StopRoutes[k]
				for t := n.RouteTripOff[r]; t < n.RouteTripOff[r+1]; t++ {
					seen[n.TripType[t]] = true
				}
			}
		}
		return seen
	}
	atFrom, atTo := at(from), at(to)
	out := []TrainTypeInfo{}
	for i, name := range n.Meta.Types {
		if atFrom[i] && atTo[i] && !(noBus && e.busTypes[i]) {
			out = append(out, TrainTypeInfo{Name: name, HighSpeed: e.fastTypes[i]})
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

func minAt(lb []int32, stops []int32) int32 {
	m := inf
	for _, s := range stops {
		m = min(m, lb[s])
	}
	return m
}

// longestWait : plus longue attente entre l'arrivée d'un train et le départ du suivant.
func (e *Engine) longestWait(dt *DayTable, j rawJourney) int32 {
	var longest, prevArr int32
	first := true
	for _, l := range j.legs {
		if l.walk {
			continue
		}
		S := int(e.Net.RouteStopOff[l.route+1] - e.Net.RouteStopOff[l.route])
		off := dt.TimeOff[l.route] + uint32(int(l.inst)*S)
		if !first {
			longest = max(longest, dt.Dep[off+uint32(l.board)]-prevArr)
		}
		prevArr, first = dt.Arr[off+uint32(l.alight)], false
	}
	return longest
}

func (e *Engine) isFast(dt *DayTable, j rawJourney) bool {
	for _, l := range j.legs {
		if !l.walk && e.fastTypes[e.Net.TripType[dt.InstTrip[dt.InstOff[l.route]+uint32(l.inst)]]] {
			return true
		}
	}
	return false
}

// selectJourneys : trajets non dominés partant avant tEnd. Un trajet avec une nuit en gare reste
// proposé tant qu'aucun autre ne part plus tard pour arriver plus tôt (pareto) : Angers → Algésiras
// par Madrid arrive neuf heures avant le trajet par le train de nuit, au voyageur de choisir.
func selectJourneys(all []rawJourney, tEnd int32) []rawJourney {
	return departingBefore(pareto(all), tEnd)
}

// pareto garde les trajets non dominés : un trajet est dominé par un autre qui part au plus tôt
// en même temps, arrive au plus tard en même temps avec au plus autant de trains, sans grande
// vitesse ni nuit en gare s'il n'en a pas lui-même (et diffère). Nécessaire pour fusionner des
// tranches de départs et des calculs (avec / sans grande vitesse) faits séparément.
func pareto(js []rawJourney) []rawJourney {
	sort.SliceStable(js, func(a, b int) bool {
		if js[a].dep != js[b].dep {
			return js[a].dep < js[b].dep
		}
		return js[a].arr < js[b].arr
	})
	out := make([]rawJourney, 0, len(js))
	for _, j := range js {
		dominated := false
		for k := 0; k < len(js) && !dominated; k++ {
			o := js[k]
			dominated = o.dep >= j.dep && o.arr <= j.arr && o.trains <= j.trains &&
				(!o.fast || j.fast) && (!o.longWait || j.longWait) &&
				(o.dep > j.dep || o.arr < j.arr || o.trains < j.trains || o.fast != j.fast || o.longWait != j.longWait)
		}
		if !dominated {
			out = append(out, j)
		}
	}
	return out
}

func departingBefore(js []rawJourney, t int32) []rawJourney {
	out := js[:0]
	for _, j := range js {
		if j.dep < t {
			out = append(out, j)
		}
	}
	return out
}

func (e *Engine) signature(dt *DayTable, j rawJourney) string {
	var b strings.Builder
	for _, l := range j.legs {
		if l.walk {
			continue
		}
		trip := dt.InstTrip[dt.InstOff[l.route]+uint32(l.inst)]
		fmt.Fprintf(&b, "%s@%d/", e.Net.TripNumber[trip], dt.Dep[dt.TimeOff[l.route]+uint32(int(l.inst)*int(e.Net.RouteStopOff[l.route+1]-e.Net.RouteStopOff[l.route])+l.board)])
	}
	return b.String()
}

// Destination : meilleur trajet vers une ville (ou gare isolée) pour l'exploration sur carte.
type Destination struct {
	Place       *Place         `json:"place"`
	DurationMin int32          `json:"duration_min"`
	Transfers   int            `json:"transfers"`
	Departure   string         `json:"departure"`
	Arrival     string         `json:"arrival"`
	Direct      *DirectSummary `json:"direct"`
}

type DirectSummary struct {
	DurationMin int32  `json:"duration_min"`
	Departure   string `json:"departure"`
	Arrival     string `json:"arrival"`
}

type arrivalBest struct {
	dur, dep, arr int32
	trains        int
}

// Explore calcule en un seul passage RAPTOR (sans destination) le trajet le plus court vers
// toutes les gares atteignables depuis `from` pour les départs de la fenêtre.
func (e *Engine) Explore(from *Place, day int, tStart, tEnd int32, maxTransfers int, noBus bool) []Destination {
	key := fmt.Sprintf("%s|%d|%d|%d|%d|%t", from.ID, day, tStart, tEnd, maxTransfers, noBus)
	e.exploreMu.Lock()
	if res, ok := e.exploreCache[key]; ok {
		e.exploreMu.Unlock()
		return res
	}
	e.exploreMu.Unlock()

	n := e.Net
	dt := e.tables.get(day)
	best := make([]arrivalBest, n.NumStops())
	direct := make([]arrivalBest, n.NumStops())
	var exclude []bool
	if noBus {
		exclude = e.withoutBus(nil)
	}
	runRaptor(n, dt, &rangeQuery{
		origins:     from.stops,
		tStart:      tStart,
		tEnd:        tEnd,
		maxRounds:   maxTransfers + 1,
		maxDuration: maxJourneyMinutes,
		exclude:     exclude,
		onArrival: func(k int, p int32, arr, dep int32) {
			dur := arr - dep
			if b := &best[p]; b.trains == 0 || dur < b.dur {
				*b = arrivalBest{dur, dep, arr, k}
			}
			if k == 1 {
				if b := &direct[p]; b.trains == 0 || dur < b.dur {
					*b = arrivalBest{dur, dep, arr, k}
				}
			}
		},
	})

	isOrigin := map[int32]bool{}
	for _, s := range from.stops {
		isOrigin[n.StopCity[s]] = true
	}
	type cityBest struct {
		best, direct      arrivalBest
		bestStop, dirStop int32
	}
	byCity := map[int32]*cityBest{}
	for s := int32(0); s < int32(n.NumStops()); s++ {
		c := n.StopCity[s]
		if best[s].trains == 0 || isOrigin[c] || (noBus && n.isBusStop(s)) {
			continue
		}
		cb := byCity[c]
		if cb == nil {
			cb = &cityBest{}
			byCity[c] = cb
		}
		if cb.best.trains == 0 || best[s].dur < cb.best.dur {
			cb.best, cb.bestStop = best[s], s
		}
		if direct[s].trains > 0 && (cb.direct.trains == 0 || direct[s].dur < cb.direct.dur) {
			cb.direct, cb.dirStop = direct[s], s
		}
	}

	origin := from.stops[0]
	out := make([]Destination, 0, len(byCity))
	for c, cb := range byCity {
		place := e.Places.byID["city:"+n.CityID[c]]
		if place == nil {
			place = e.Places.byID["station:"+n.StopID[cb.bestStop]]
		}
		d := Destination{
			Place:       place,
			DurationMin: cb.best.dur,
			Transfers:   cb.best.trains - 1,
			Departure:   fmtTime(n.TimeAt(cb.best.dep, origin)),
			Arrival:     fmtTime(n.TimeAt(cb.best.arr, cb.bestStop)),
		}
		if cb.direct.trains > 0 {
			d.Direct = &DirectSummary{
				DurationMin: cb.direct.dur,
				Departure:   fmtTime(n.TimeAt(cb.direct.dep, origin)),
				Arrival:     fmtTime(n.TimeAt(cb.direct.arr, cb.dirStop)),
			}
		}
		out = append(out, d)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].DurationMin != out[b].DurationMin {
			return out[a].DurationMin < out[b].DurationMin
		}
		return out[a].Place.Name < out[b].Place.Name
	})

	e.exploreMu.Lock()
	if len(e.exploreOrder) >= 64 {
		delete(e.exploreCache, e.exploreOrder[0])
		e.exploreOrder = e.exploreOrder[1:]
	}
	e.exploreCache[key] = out
	e.exploreOrder = append(e.exploreOrder, key)
	e.exploreMu.Unlock()
	return out
}
