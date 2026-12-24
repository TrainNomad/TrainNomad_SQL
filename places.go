package main

import (
	"sort"
	"strings"
	"unicode"
)

// Place est une origine / destination : une ville (toutes ses gares) ou une gare précise.
type Place struct {
	Type    string  `json:"type"` // "city" | "station"
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	City    string  `json:"city,omitempty"`
	Country string  `json:"country"`
	Lat     float32 `json:"lat"`
	Lon     float32 `json:"lon"`
	// nombre de gares (villes) ; utile au front pour afficher « Paris (toutes les gares) »
	Stations int `json:"stations,omitempty"`
	// "port" pour un port de ferry (icône bateau dans le front), "bus" pour un arrêt de car ; absent pour une gare
	Kind string `json:"kind,omitempty"`

	stops   []int32
	weight  float32
	busOnly bool // arrêt de car, ou ville sans autre arrêt : masqué de l'autocomplétion sans include_bus
}

type placeEntry struct {
	norm   string
	tokens []string
	place  *Place
}

type PlaceIndex struct {
	byID    map[string]*Place
	byStop  []*Place // gare de chaque arrêt du réseau
	entries []placeEntry
}

var foldMap = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'ç': "c", 'è': "e", 'é': "e", 'ê': "e",
	'ë': "e", 'ì': "i", 'í': "i", 'î': "i", 'ï': "i", 'ñ': "n", 'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o",
	'ö': "o", 'ø': "o", 'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'ÿ': "y", 'œ': "oe", 'æ': "ae",
	'ß': "ss", 'ł': "l", 'š': "s", 'ž': "z", 'č': "c", 'ř': "r", 'ě': "e", 'ő': "o", 'ű': "u",
}

// normalize : minuscules, sans accents, ponctuation -> espace ("Genève-Cornavin" -> "geneve cornavin").
func normalize(s string) string {
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(s) {
		if f, ok := foldMap[r]; ok {
			b.WriteString(f)
			space = false
		} else if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
			space = false
		} else if unicode.IsLetter(r) {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// cityAliases : nom local ou anglais des grandes villes dont le réseau porte le nom français, par
// identifiant Wikidata. Sans eux « Roma » désigne Roman (Bulgarie) et « Köln » Kolno (Pologne).
var cityAliases = map[string][]string{
	"Q220": {"Roma"}, "Q490": {"Milano"}, "Q2634": {"Napoli"}, "Q495": {"Torino"}, "Q641": {"Venezia", "Venice"},
	"Q2044": {"Firenze"}, "Q1449": {"Genova", "Genoa"}, "Q1891": {"Bologna"}, "Q617": {"Padova", "Padua"},
	"Q2028": {"Verona"}, "Q13375": {"Pisa"}, "Q3376": {"Trento"}, "Q13670": {"Siracusa"}, "Q6247": {"Mantova"},
	"Q6761": {"Livorno"}, "Q84": {"London"}, "Q23436": {"Edinburgh"}, "Q1741": {"Wien", "Vienna"},
	"Q34713": {"Salzburg"}, "Q1085": {"Praha"}, "Q43453": {"Plzeň"}, "Q365": {"Köln"}, "Q1726": {"München"},
	"Q1794": {"Frankfurt", "Frankfurt am Main"}, "Q2090": {"Nürnberg"}, "Q1055": {"Hamburg"},
	"Q1715": {"Hannover", "Hanover"}, "Q24879": {"Bremen"}, "Q1731": {"Dresden"}, "Q3138": {"Trier"},
	"Q1017": {"Aachen"}, "Q1720": {"Mainz"}, "Q3104": {"Koblenz"}, "Q2978": {"Regensburg"},
	"Q2833": {"Freiburg", "Freiburg im Breisgau"}, "Q3834": {"Konstanz"}, "Q12892": {"Antwerpen", "Antwerp"},
	"Q1296": {"Gent", "Ghent"}, "Q12994": {"Brugge"}, "Q239": {"Brussel", "Brussels"}, "Q118958": {"Leuven"},
	"Q162022": {"Mechelen"}, "Q12995": {"Kortrijk"}, "Q12996": {"Oostende", "Ostend"},
	"Q36600": {"Den Haag", "The Hague"}, "Q597": {"Lisboa", "Lisbon"}, "Q8717": {"Sevilla", "Seville"},
	"Q5818": {"Córdoba"}, "Q10305": {"Zaragoza"}, "Q1492": {"Barcelona"}, "Q8818": {"Valencia", "València"},
	"Q8810": {"Granada"}, "Q10313": {"San Sebastián", "Donostia"}, "Q10282": {"Pamplona", "Iruña"},
	"Q8757": {"A Coruña", "La Coruña"}, "Q15088": {"Tarragona"}, "Q7038": {"Girona", "Gerona"},
	"Q15090": {"Lleida"}, "Q15682": {"Cádiz"}, "Q270": {"Warszawa", "Warsaw"}, "Q31487": {"Kraków"},
	"Q3711": {"Beograd"}, "Q1524": {"Athina", "Athens"}, "Q1748": {"København", "Copenhagen"},
	"Q19660": {"București", "Bucharest"}, "Q71": {"Geneva", "Genf"}, "Q78": {"Basel"}, "Q70": {"Bern"},
	"Q4191": {"Luzern"}, "Q25287": {"Gothenburg"}, "Q21422680": {"Thessaloniki"},
}

func NewPlaceIndex(n *Network) *PlaceIndex {
	ix := &PlaceIndex{byID: map[string]*Place{}, byStop: make([]*Place, len(n.StopID))}
	add := func(p *Place) {
		ix.byID[p.ID] = p
		norm := normalize(p.Name)
		ix.entries = append(ix.entries, placeEntry{norm, strings.Fields(norm), p})
	}
	alias := func(c int, p *Place) {
		for _, a := range cityAliases[n.CityID[c]] {
			norm := normalize(a)
			ix.entries = append(ix.entries, placeEntry{norm, strings.Fields(norm), p})
		}
	}
	for c := range n.CityID {
		stops := n.CityStops[c]
		if len(stops) < 2 {
			continue // ville à gare unique : seule la gare est proposée
		}
		busOnly := true
		for _, s := range stops {
			busOnly = busOnly && n.isBusStop(s)
		}
		add(&Place{
			Type: "city", ID: "city:" + n.CityID[c], Name: n.CityName[c], Country: n.CityCountry[c],
			Lat: n.CityLat[c], Lon: n.CityLon[c], Stations: len(stops), stops: stops, weight: n.CityWeight[c],
			busOnly: busOnly,
		})
		alias(c, ix.byID["city:"+n.CityID[c]])
	}
	for s := range n.StopID {
		c := n.StopCity[s]
		p := &Place{
			Type: "station", ID: "station:" + n.StopID[s], Name: n.StopName[s], City: n.CityName[c],
			Country: n.StopCountry[s], Lat: n.StopLat[s], Lon: n.StopLon[s],
			stops: []int32{int32(s)}, weight: n.StopWeight[s],
		}
		if s < len(n.StopKind) && n.StopKind[s] == 1 {
			p.Kind = "port"
		} else if n.isBusStop(int32(s)) {
			p.Kind, p.busOnly = "bus", true
		}
		ix.byStop[s] = p
		add(p)
		if len(n.CityStops[c]) == 1 {
			alias(int(c), p)
		}
		// seule gare de sa ville, sous un autre nom : trouvable aussi par le nom de la ville
		// (« saint aubin des landes » -> gare Les Lacs)
		if norm := normalize(n.CityName[c]); len(n.CityStops[c]) == 1 && norm != "" && norm != normalize(p.Name) {
			ix.entries = append(ix.entries, placeEntry{norm, strings.Fields(norm), p})
		}
		// port : trouvable aussi sans la parenthèse. « Rønne (port) » est rangé dans la commune de Bornholm,
		// « Virtsu (port) » dans celle de Lääneranna : le nom seul ne désignait rien
		if base, _, ok := strings.Cut(p.Name, " ("); ok && p.Kind == "port" {
			norm := normalize(base)
			ix.entries = append(ix.entries, placeEntry{norm, strings.Fields(norm), p})
		}
	}
	return ix
}

// Search : autocomplétion (préfixe du nom complet ou d'un mot), villes en tête à score égal.
func (ix *PlaceIndex) Search(q string, limit int) []*Place {
	nq := normalize(q)
	if nq == "" {
		return nil
	}
	qTokens := strings.Fields(nq)
	type hit struct {
		p     *Place
		score int
	}
	var hits []hit
	for _, e := range ix.entries {
		score := 0
		switch {
		case e.norm == nq:
			score = 4
		case strings.HasPrefix(e.norm, nq):
			score = 3
		default:
			// chaque mot de la requête doit préfixer un mot du nom
			ok := true
			for _, qt := range qTokens {
				found := false
				for _, t := range e.tokens {
					if strings.HasPrefix(t, qt) {
						found = true
						break
					}
				}
				if !found {
					ok = false
					break
				}
			}
			if ok {
				score = 2
			}
		}
		if score > 0 {
			if e.place.Type == "city" {
				score++
			}
			hits = append(hits, hit{e.place, score})
		}
	}
	sort.SliceStable(hits, func(a, b int) bool {
		if hits[a].score != hits[b].score {
			return hits[a].score > hits[b].score
		}
		return hits[a].p.weight > hits[b].p.weight
	})
	out := make([]*Place, 0, limit)
	seen := map[*Place]bool{} // une gare peut correspondre par son nom et par celui de sa ville
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		if !seen[h.p] {
			seen[h.p] = true
			out = append(out, h.p)
		}
	}
	return out
}

// maxCityStations : nombre de gares listées sous une ville dans l'autocomplétion.
const maxCityStations = 8

// Autocomplete : comme Search, mais chaque ville est suivie de ses gares (les plus fréquentées
// d'abord), y compris celles dont le nom ne contient pas la requête (« rennes » -> Rennes, puis
// Rennes et Pontchaillou). Une gare dont la ville est proposée n'apparaît que sous sa ville.
// includeBus=false : sans les arrêts de car ni les villes qui n'ont qu'eux.
func (ix *PlaceIndex) Autocomplete(q string, limit int, includeBus bool) []*Place {
	hits := ix.Search(q, limit)
	if !includeBus {
		hits = ix.Search(q, limit*3) // de quoi remplacer les arrêts de car écartés
		kept := hits[:0]
		for _, p := range hits {
			if !p.busOnly {
				kept = append(kept, p)
			}
		}
		hits = kept
		if len(hits) > limit {
			hits = hits[:limit]
		}
	}
	children := map[*Place][]*Place{}
	listed := map[*Place]bool{}
	for _, p := range hits {
		if p.Type != "city" {
			continue
		}
		stations := make([]*Place, 0, len(p.stops))
		for _, s := range p.stops {
			if st := ix.byStop[s]; includeBus || !st.busOnly {
				stations = append(stations, st)
			}
		}
		sort.SliceStable(stations, func(a, b int) bool { return stations[a].weight > stations[b].weight })
		for _, st := range stations {
			listed[st] = true
		}
		if len(stations) > maxCityStations {
			stations = stations[:maxCityStations]
		}
		children[p] = stations
	}
	out := make([]*Place, 0, limit)
	for _, p := range hits {
		if listed[p] {
			continue
		}
		out = append(out, p)
		out = append(out, children[p]...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Resolve accepte un identifiant renvoyé par /stations ("city:…", "station:…") ou un nom.
func (ix *PlaceIndex) Resolve(v string) *Place {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if p, ok := ix.byID[v]; ok {
		return p
	}
	// nom exact d'abord (« Bar », Monténégro, avant Bari) : une ville avant une gare, puis la plus fréquentée
	var best, port *Place
	nq := normalize(v)
	for _, e := range ix.entries {
		if e.norm != nq || nq == "" {
			continue
		}
		p := e.place
		if best == nil || (p.Type == "city") != (best.Type == "city") && p.Type == "city" ||
			p.Type == best.Type && p.weight > best.weight {
			best = p
		}
		if p.Kind == "port" && normalize(p.City) == nq && (port == nil || p.weight > port.weight) {
			port = p
		}
	}
	// le port de la ville de ce nom avant une gare homonyme d'une autre ville (« Bastia » : la Corse, pas la
	// gare de Bastia Umbra)
	if port != nil && best.Type != "city" && normalize(best.City) != nq {
		best = port
	}
	if best != nil {
		return best
	}
	if res := ix.Search(v, 1); len(res) > 0 {
		return res[0]
	}
	return nil
}
