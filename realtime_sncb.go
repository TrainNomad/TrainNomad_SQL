package main

// Temps réel SNCB (Belgique) : flux GTFS-RT officiel, protégé par une clé d'abonnement (portail open data de la
// SNCB, en-tête Ocp-Apim-Subscription-Key). Prêt, mais inactif tant que l'adresse et la clé ne sont pas réglées :
//
//   REALTIME=...,SNCB
//   SNCB_RT_URL=<adresse du flux trip updates donnée par le portail>
//   SNCB_RT_ALERTS_URL=<adresse du flux service alerts> (facultatif)
//   SNCB_RT_KEY=<clé d'abonnement>
//
// Le flux désigne les trains par trip_id ("88____:046::8895505:8886009:7:920:20261213"), sans numéro : le GTFS
// théorique de la SNCB (sans clé, celui du réseau), rechargé une fois par jour, donne le numéro (trip_short_name).
// Gares : code UIC dans stop_id ("8814001_7" ou "S8814001"), sinon retrouvées par leur heure.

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
	"strings"
	"sync"
	"time"
)

const sncbStaticURL = "https://api-management-discovery-production.azure-api.net/api/gtfs/feed/nmbssncb/static"

var reSNCBUIC = regexp.MustCompile(`(?:^|\D)(\d{7})(?:_\w*)?$`)

func init() {
	sncbNumbers := &rtTripNumbers{name: "SNCB", url: sncbStaticURL, prefix: "gt:nmbssncb:"}
	rtSources["SNCB"] = rtSource{
		op:          "SNCB",
		urlEnv:      "SNCB_RT_URL",
		alertURLEnv: "SNCB_RT_ALERTS_URL",
		keyEnv:      "SNCB_RT_KEY",
		keyHeader:   "Ocp-Apim-Subscription-Key",
		key:         func(string, string, string) (string, string, bool) { return "", "", false },
		keys: func(tripID, _ string, t *rtTrain) []string {
			for i := range t.stops {
				t.stops[i].seq = 0 // positions du flux SNCB, pas celles du réseau
			}
			if n := sncbNumbers.number(tripID); n != "" {
				return []string{n}
			}
			return nil
		},
		uic:     func(stopID string) string { return firstOr(reSNCBUIC.FindStringSubmatch(stopID), 1) },
		prepare: sncbNumbers.prepare,
	}
}

// rtTripNumbers : trip_id -> numéro du train (trip_short_name), tiré d'un GTFS théorique rechargé une fois par jour.
type rtTripNumbers struct {
	name, url string
	prefix    string // retiré des trip_id du GTFS et du flux ("gt:nmbssncb:")

	mu      sync.RWMutex
	numbers map[string]string
	loaded  time.Time
	tried   time.Time
	loading sync.Mutex
}

func (n *rtTripNumbers) number(tripID string) string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.numbers[strings.TrimPrefix(tripID, n.prefix)]
}

func (n *rtTripNumbers) prepare(ctx context.Context, rt *Realtime) error {
	n.mu.RLock()
	have, loaded, tried := n.numbers != nil, n.loaded, n.tried
	n.mu.RUnlock()
	if have && (time.Since(loaded) < 20*time.Hour || time.Since(tried) < 30*time.Minute) {
		return nil
	}
	n.loading.Lock()
	defer n.loading.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	data, err := rt.downloadMax(ctx, n.url, 128<<20)
	var nums map[string]string
	if err == nil {
		nums, err = n.parse(data)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tried = time.Now()
	if err != nil {
		if have {
			log.Printf("temps réel %s : GTFS du jour indisponible (%v), on garde le précédent", n.name, err)
			return nil
		}
		return fmt.Errorf("GTFS %s : %w", n.name, err)
	}
	n.numbers, n.loaded = nums, time.Now()
	log.Printf("temps réel %s : GTFS chargé (%d trajets)", n.name, len(nums))
	return nil
}

func (n *rtTripNumbers) parse(data []byte) (map[string]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if f.Name != "trips.txt" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		r := csv.NewReader(rc)
		r.FieldsPerRecord = -1
		head, err := r.Read()
		if err != nil {
			return nil, err
		}
		idCol, numCol := -1, -1
		for i, h := range head {
			switch strings.TrimPrefix(h, string(rune(0xFEFF))) {
			case "trip_id":
				idCol = i
			case "trip_short_name":
				numCol = i
			}
		}
		if idCol < 0 || numCol < 0 {
			return nil, errors.New("trips.txt sans trip_id ou trip_short_name")
		}
		out := map[string]string{}
		for {
			rec, err := r.Read()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if idCol < len(rec) && numCol < len(rec) && strings.TrimSpace(rec[numCol]) != "" {
				out[strings.TrimPrefix(rec[idCol], n.prefix)] = strings.TrimSpace(rec[numCol])
			}
		}
		if len(out) == 0 {
			return nil, errors.New("aucun numéro de train")
		}
		return out, nil
	}
	return nil, errors.New("trips.txt absent")
}
