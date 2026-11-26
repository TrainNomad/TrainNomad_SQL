package main

// Temps réel Irish Rail (Intercity, DART, Commuter) : API publique d'Irish Rail, sans clé, interrogée train par
// train comme Trenitalia (rtOnDemand) : seulement les trains de /search qui partent dans les 2 h ou roulent.
//
//   getTrainMovementsXML?TrainId=A221&TrainDate=24 Nov 2026
//     → un <objTrainMovements> par point du parcours : heures prévues, attendues et réelles (hh:mm:ss, heure de
//       Dublin), LocationType O (origine), S (arrêt), D (terminus), T (point de passage sans arrêt, ignoré)
// Le code du train ("A221") est celui du GTFS (trip_short_name), donc le numéro des trains du réseau.
// L'heure prévue est ramenée à la minute, comme le réseau, pour retrouver les gares par leur heure.

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

const irBase = "https://api.irishrail.ie/realtime/realtime.asmx/"

func init() {
	onDemandFetchers["IRISH_RAIL"] = irDownload
}

var dublinOnce sync.Once
var dublinLoc *time.Location

func dublinTZ() *time.Location {
	dublinOnce.Do(func() {
		var err error
		if dublinLoc, err = time.LoadLocation("Europe/Dublin"); err != nil {
			dublinLoc = time.UTC // même heure qu'à Dublin en hiver
		}
	})
	return dublinLoc
}

type irMovement struct {
	TrainCode    string `xml:"TrainCode"`
	TrainDate    string `xml:"TrainDate"`
	LocationType string `xml:"LocationType"`
	SchedArr     string `xml:"ScheduledArrival"`
	SchedDep     string `xml:"ScheduledDeparture"`
	ExpArr       string `xml:"ExpectedArrival"`
	ExpDep       string `xml:"ExpectedDeparture"`
	Arr          string `xml:"Arrival"`
	Dep          string `xml:"Departure"`
}

type irMovements struct {
	Items []irMovement `xml:"objTrainMovements"`
}

// irDownload : le train pour chacune des dates (AAAA-MM-JJ) où il a circulé, par rtKey.
func irDownload(ctx context.Context, od *rtOnDemand, number string, days []string) (map[string]*rtTrain, error) {
	out := map[string]*rtTrain{}
	for _, d := range days {
		day, err := time.ParseInLocation("2006-01-02", d, dublinTZ())
		if err != nil {
			continue
		}
		q := url.Values{"TrainId": {strings.ToUpper(number)}, "TrainDate": {day.Format("02 Jan 2006")}}
		data, err := od.getURL(ctx, irBase+"getTrainMovementsXML?"+q.Encode())
		if err != nil {
			return nil, err
		}
		t, err := parseIrishRail(data, day)
		if err != nil {
			return nil, err
		}
		if t != nil {
			out[rtKey(number, d)] = t
		}
	}
	return out, nil
}

// parseIrishRail : train au format commun (heures en s Unix) ; nil si le train ne circule pas ce jour-là.
func parseIrishRail(data []byte, day time.Time) (*rtTrain, error) {
	var m irMovements
	if err := xml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("réponse Irish Rail illisible : %w", err)
	}
	if len(m.Items) == 0 {
		return nil, nil
	}
	base := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, dublinTZ())
	var last int64 = -1 // dernière heure prévue lue (s depuis minuit) : un passage sous minuit ajoute un jour
	shift := int64(0)
	// clock : "15:27:30" -> secondes depuis minuit du jour du train ; -1 si absente ("", "00:00:00")
	clock := func(s string) int64 {
		s = strings.TrimSpace(s)
		if s == "" || s == "00:00:00" {
			return -1
		}
		var h, mi, se int64
		if _, err := fmt.Sscanf(s, "%d:%d:%d", &h, &mi, &se); err != nil {
			return -1
		}
		return h*3600 + mi*60 + se
	}
	at := func(sec int64) int64 { return base.Add(time.Duration(sec) * time.Second).Unix() }
	t := &rtTrain{}
	for _, it := range m.Items {
		typ := strings.TrimSpace(it.LocationType)
		sa, sd := clock(it.SchedArr), clock(it.SchedDep)
		ref := sd
		if ref < 0 {
			ref = sa
		}
		if ref >= 0 {
			if last >= 0 && ref+shift < last-12*3600 {
				shift += 86400
			}
			last = ref + shift
		}
		if typ != "O" && typ != "S" && typ != "D" {
			continue // point de passage : pas une gare du réseau
		}
		var st rtStop
		// prévue à la minute ; réelle (ou attendue) = prévue + écart, pour ne pas compter les secondes comme un retard
		set := func(sched int64, real, exp string, outSched, outReal *int64) {
			if sched < 0 {
				return
			}
			sched += shift
			*outSched = at(sched / 60 * 60)
			r := clock(real)
			if r < 0 {
				r = clock(exp)
			}
			if r < 0 {
				return
			}
			r += shift
			if r < sched-12*3600 {
				r += 86400
			}
			*outReal = *outSched + (r - sched)
		}
		if typ != "O" {
			set(sa, it.Arr, it.ExpArr, &st.arrSched, &st.arrReal)
		}
		if typ != "D" {
			set(sd, it.Dep, it.ExpDep, &st.depSched, &st.depReal)
		}
		if st.arrSched != 0 || st.depSched != 0 {
			t.stops = append(t.stops, st)
		}
	}
	if len(t.stops) == 0 {
		return nil, nil
	}
	return t, nil
}
