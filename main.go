package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // fuseaux embarqués : l'image Docker n'a pas besoin de /usr/share/zoneinfo
)

func findNetwork() string {
	if p := os.Getenv("NETWORK_PATH"); p != "" {
		return p
	}
	for _, p := range []string{"network.bin.gz", "network.bin", "../gtfs/network.bin.gz"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "network.bin.gz"
}

// envInt : entier lu dans l'environnement, borné ; def si absent ou invalide.
func envInt(name string, def, min, max int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		log.Printf("%s=%q ignoré (entier entre %d et %d attendu), valeur %d", name, v, min, max, def)
		return def
	}
	return n
}

// loadPrivateEnv : clés et adresses privées (API officielles sous clé) lues dans prive/.env, jamais commité
// (exclu par .git/info/exclude). Une variable déjà réglée dans l'environnement garde sa valeur. Absent sur le
// serveur : rien ne change.
func loadPrivateEnv() {
	path := os.Getenv("PRIVATE_ENV")
	if path == "" {
		path = "prive/.env"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if !ok || k == "" || v == "" {
			continue
		}
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
			n++
		}
	}
	log.Printf("%s : %d variable(s) privée(s) chargée(s)", path, n)
}

func main() {
	loadPrivateEnv()
	// Le GC devient agressif avant d'approcher la limite (VM Oracle de 1 Go partagée par trois API :
	// régler MEMORY_LIMIT_MB par API dans /etc/trainnomad/<api>.env).
	memMB := envInt("MEMORY_LIMIT_MB", 350, 64, 16384)
	debug.SetMemoryLimit(int64(memMB) << 20)
	// Journées dépliées gardées en cache (≈ 35-40 Mo chacune) : 2 suffisent pour aujourd'hui et une autre date.
	dayCacheSize = envInt("DAY_CACHE", dayCacheSize, 1, 8)
	// Durée maximale d'un trajet : 36 h par défaut ; 48 h pour les très longs voyages (Paris - Riga), au prix
	// d'un jour de plus par journée en cache (≈ +10-15 Mo chacune) et de recherches longues plus lentes
	setMaxJourneyHours(envInt("MAX_JOURNEY_HOURS", 36, 24, 72))
	log.Printf("limite mémoire %d Mo, %d journée(s) en cache, trajets de %d h au plus", memMB, dayCacheSize, maxJourneyMinutes/60)

	app := &App{
		started: time.Now(),
		url:     os.Getenv("NETWORK_URL"), // Release GitHub du dépôt TrainNomad_GTFS ; vide = fichier local uniquement
		token:   os.Getenv("RELOAD_TOKEN"),
		client:  &http.Client{Timeout: 2 * time.Minute},
	}
	// Vérification périodique facultative : par défaut, l'API est prévenue par POST /reload (GitHub Action).
	if v := os.Getenv("NETWORK_REFRESH"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= time.Minute {
			app.every = d
		} else {
			log.Printf("NETWORK_REFRESH=%q ignoré (durée Go ≥ 1m attendue, ex. 30m, 2h)", v)
		}
	}

	// 1. Réseau distant (le plus récent) ; 2. à défaut, celui embarqué dans l'image.
	if app.url != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if _, err := app.refresh(ctx); err != nil {
			log.Printf("réseau distant indisponible au démarrage (%v), repli sur le fichier local", err)
		}
		cancel()
	}
	if app.cur.Load() == nil {
		path := findNetwork()
		data, err := os.ReadFile(path)
		if err != nil {
			log.Fatalf("chargement de %s : %v", path, err)
		}
		st, err := buildState(data, "file:"+path)
		if err != nil {
			log.Fatalf("chargement de %s : %v", path, err)
		}
		app.publish(st)
	}
	if app.url != "" && app.every > 0 {
		go app.watch()
		log.Printf("vérification de %s toutes les %s", app.url, app.every)
	}
	if app.url != "" && app.token == "" {
		log.Printf("RELOAD_TOKEN absent : POST /reload désactivé, le réseau ne sera rechargé qu'au redémarrage")
	}

	// Temps réel : désactivé tant que REALTIME (ex. REALTIME=SNCF,NS,RENFE) n'est pas réglé, en local ou dans
	// /etc/trainnomad/europe.env. REALTIME_SNCF=1 (premier réglage) vaut REALTIME=SNCF.
	// Actualisé en tâche de fond, une boucle par compagnie, sans bloquer le démarrage.
	rtOps := strings.Split(os.Getenv("REALTIME"), ",")
	if os.Getenv("REALTIME_SNCF") == "1" {
		rtOps = append(rtOps, "SNCF")
	}
	if rt := newRealtime(rtOps, 0); rt.enabled() {
		every := 60 * time.Second
		if v := os.Getenv("REALTIME_REFRESH"); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d >= 20*time.Second {
				every = d
			} else {
				log.Printf("REALTIME_REFRESH=%q ignoré (durée Go ≥ 20s attendue, ex. 60s, 2m)", v)
			}
		}
		rt.every = every
		app.rt = rt
		app.rt.run()
		log.Printf("temps réel activé (%s), actualisé toutes les %s", strings.Join(rt.operators(), ", "), every)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8000" // Europe : 8000, guides : 8001, TGVmax : 8002 (tous lançables en même temps en local)
	}
	log.Printf("écoute sur :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, app.routes()))
}
