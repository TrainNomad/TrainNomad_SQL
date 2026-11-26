# API TrainNomad (moteur Go / RAPTOR)

Toutes les routes sont en `GET`, les réponses en JSON (compressées en gzip si le client l'accepte), CORS ouvert.

**Heures** : toujours au format ISO 8601 **en heure locale de la gare concernée, avec son décalage**
(`2026-09-17T09:31:00+01:00` à Londres, `2026-09-17T12:55:00+02:00` à Paris). Pour afficher « 09:31 »,
prendre les caractères 11 à 16. Ne pas convertir dans le fuseau du navigateur.

**Identifiants de lieux** : `city:TL4916` (Paris, toutes gares) ou `station:8727100` (Paris Gare du Nord).
Utiliser de préférence l'`id` renvoyé par `/stations`. Un nom (« Paris », « Lyon Part-Dieu ») fonctionne aussi.

---

## `GET /stations?q=par&limit=10`

Autocomplétion (sans accents, préfixe du nom ou d'un mot). Les villes à plusieurs gares sont proposées en premier. Chaque ville est suivie de ses gares (8 au plus, les plus fréquentées d'abord), même si leur nom ne contient pas la recherche : « rennes » renvoie la ville Rennes, puis les gares Rennes et Pontchaillou.

```json
{ "results": [
  { "type": "city", "id": "city:TL4916", "name": "Paris", "country": "FR", "lat": 48.85, "lon": 2.35, "stations": 9 },
  { "type": "station", "id": "station:8727100", "name": "Paris Gare du Nord", "city": "Paris", "country": "FR", "lat": 48.88, "lon": 2.35 }
]}
```

## `GET /search`

| paramètre | défaut | description |
|---|---|---|
| `from` (alias `origin`) | — | id ou nom du départ |
| `to` (alias `destination`) | — | id ou nom de l'arrivée |
| `date` | aujourd'hui | `YYYY-MM-DD`, date locale au départ |
| `time` (alias `departure_time`) | `00:00` | `HH:MM`, heure locale minimale de départ |
| `limit` | 10 (max 50) | nombre de trajets |
| `max_transfers` | 6 (max 8) | nombre maximal de correspondances |
| `train_types` | — | types de train autorisés, séparés par des virgules (`SNCF TER,SNCF Intercités`) : le calcul n'emprunte que ces trains. La réponse liste dans `available_train_types` (`name`, `high_speed`) les types desservant le départ et l'arrivée |
| `long_wait` | — | `0` : écarte les trajets avec une nuit en gare (plus de 5 h d'attente en correspondance, signalés par `"long_wait": true`) |

Réponse : trajets triés par heure de départ. Seuls les trajets « non dominés » sont renvoyés : un trajet
disparaît si un autre part plus tard, arrive plus tôt et a au plus autant de correspondances. Les trajets
beaucoup plus longs que le plus rapide sont aussi écartés.

```json
{
  "from": { "type": "station", "id": "station:7015400", "name": "London St Pancras International", ... },
  "to":   { "type": "city", "id": "city:TL4790", "name": "Marseille", ... },
  "date": "2026-09-17", "time": "09:00",
  "count": 1,
  "next": { "date": "2026-09-17", "time": "09:32" },
  "compute_ms": 2,
  "journeys": [{
    "id": "9014-2609170931_6177-2609171410",
    "departure": "2026-09-17T09:31:00+01:00",
    "arrival": "2026-09-17T17:14:00+02:00",
    "duration_min": 403,
    "transfers": 1,
    "from": { "id": "station:7015400", "name": "London St Pancras International", "city": "London", "country": "GB", "lat": 51.53, "lon": -0.12 },
    "to":   { "id": "station:8775100", "name": "Marseille St-Charles", "city": "Marseille", "country": "FR", "lat": 43.30, "lon": 5.38 },
    "operators": ["EUROSTAR", "SNCF"],
    "train_types": ["Eurostar", "TGV INOUI"],
    "legs": [
      { "type": "train",
        "from": { "id": "station:7015400", "name": "London St Pancras International", ... },
        "to":   { "id": "station:8727100", "name": "Paris Gare du Nord", ... },
        "departure": "2026-09-17T09:31:00+01:00", "arrival": "2026-09-17T12:55:00+02:00", "duration_min": 144,
        "operator": "EUROSTAR", "operator_name": "Eurostar", "train_type": "Eurostar", "train_number": "9014",
        "headsign": "Paris Gare du Nord", "checkin_min": 45,
        "stops": [ { "id": "...", "name": "...", "lat": 0, "lon": 0, "departure": "..." }, { "...": "...", "arrival": "..." } ] },
      { "type": "transfer",
        "from": { "name": "Paris Gare du Nord", ... }, "to": { "name": "Paris Gare de Lyon", ... },
        "transfer_kind": "city", "duration_min": 46, "min_transfer_min": 46, "wait_min": 75 },
      { "type": "train", "...": "TGV INOUI 6177 Paris Gare de Lyon 14:10 -> Marseille St-Charles 17:14" }
    ]
  }]
}
```

- `legs` alterne `train` et `transfer` (autant de `train` que `transfers + 1`).
- `transfer_kind` : `same_station` (changement de quai), `walk` (gares proches, à pied),
  `city` (traversée de ville en transport urbain, ex. Paris Nord → Gare de Lyon).
  `wait_min` = temps total entre l'arrivée et le départ suivant.
- `checkin_min` (> 0 seulement pour l'Eurostar vers/depuis Londres) : fermeture de l'enregistrement avant le départ.
- `stops` : tous les arrêts du train entre la montée et la descente, avec coordonnées (tracé sur la carte).
- Pagination : rappeler `/search` avec `date=next.date&time=next.time`.

## `GET /explorer?from=Paris&date=2026-09-17&time=06:00&max_transfers=2&limit=500`

Toutes les destinations atteignables dans la journée (départs entre `time` et minuit), avec le trajet le plus court.
`max_transfers` vaut 2 par défaut (maximum 6). Réponse triée par durée :

```json
{
  "from": { "type": "city", "id": "city:TL4916", "name": "Paris", ... },
  "date": "2026-09-17", "time": "06:00", "max_transfers": 2, "count": 2941, "compute_ms": 39,
  "destinations": [{
    "place": { "type": "city", "id": "city:TL4718", "name": "Lyon", "country": "FR", "lat": 45.76, "lon": 4.83, "stations": 7 },
    "duration_min": 116, "transfers": 0,
    "departure": "2026-09-17T09:00:00+02:00", "arrival": "2026-09-17T10:56:00+02:00",
    "direct": { "duration_min": 116, "departure": "...", "arrival": "..." }
  }]
}
```

`direct` vaut `null` s'il n'existe pas de train direct. Pour afficher les détails d'une destination,
appeler `/search?from=<from.id>&to=<place.id>`.

## Temps réel (désactivé par défaut)

Activé par la variable d'environnement `REALTIME=SNCF,NS,RENFE,EUROSTAR,TRENITALIA,IRISH_RAIL` (compagnies voulues ; `REALTIME_SNCF=1`, premier
réglage, vaut `REALTIME=SNCF`). Rythme : `REALTIME_REFRESH`, 60s par défaut, minimum 20s. Sans elle, rien ne change :
pas de téléchargement, pas de champ supplémentaire, `/realtime` répond `503 realtime_disabled`.

| Compagnie | Source (GTFS-RT, sans clé) | Ce qu'elle donne |
|---|---|---|
| `SNCF` | transport.data.gouv.fr (`sncf-gtfs-rt-trip-updates`, `sncf-gtfs-rt-service-alerts`) | retard à chaque gare, trains supprimés, arrêts non desservis, messages voyageurs. Trains publiés environ 1 h avant leur départ. Tous les TER sont lus (identifiants `OCESN`, mais aussi `OCESA`, `OCEEA`, `OCELO`, `OCEBO` de certaines régions). Si plus aucun train du flux n'est reconnu (changement d'identifiants, la SNCF passant ses sources en NeTEx / SIRI), `realtime.feeds.SNCF.error` le signale |
| `PKP` | **Relais non officiel, à ne pas activer en production** (à remplacer par l'API officielle PKP PLK pdp-api.plk-sa.pl, sous clé). mkuran.pl (`mkuran.pl/gtfs/polish_trains/updates.pb`, données ouvertes PKP PLK) + son GTFS (`polish_trains.zip`, rechargé une fois par jour, ≈ 35 Mo) pour les numéros et heures prévues | trains de Pologne (PKP Intercity, PolRegio, Koleje Mazowieckie, Śląskie, Dolnośląskie, Wielkopolskie, Małopolskie, ŁKA, Arriva) : retard à chaque gare, trains supprimés, arrêts supprimés. Le flux ne donne que l'heure réelle : retard calculé avec l'heure prévue du GTFS. Actualisé toutes les 2 min au plus (flux de 6 Mo). Compte environ 50 Mo de mémoire en plus |
| `IRISH_RAIL` | API publique Irish Rail (`api.irishrail.ie/realtime/realtime.asmx/getTrainMovementsXML`, sans clé), code du train = numéro du réseau ("A221") | Intercity, DART, Commuter : heure réelle aux gares passées, heure attendue aux suivantes. **Interrogé train par train**, comme Trenitalia (mêmes règles : trains qui partent dans les 2 h ou roulent, cache 1 min). Pas d'information de suppression |
| `SNCB` | flux GTFS-RT officiel, **à clé** : `SNCB_RT_URL` (trip updates), `SNCB_RT_ALERTS_URL` (facultatif), `SNCB_RT_KEY` (clé d'abonnement du portail open data SNCB, en-tête `Ocp-Apim-Subscription-Key`). Numéros tirés du GTFS SNCB rechargé une fois par jour | prêt mais non testé (pas de clé) : sans ces variables, la compagnie est ignorée et un message l'indique au démarrage |
| `NS` | OVapi (`gtfs.ovapi.nl/nl/trainUpdates.pb`, numéro de train dans l'extension OVapi) | retard aux gares (environ 60 % des arrêts ont une heure ; ailleurs, dernier retard connu), trains supprimés |
| `RENFE` | `gtfsrt.renfe.com/trip_updates_LD.pb` (grandes lignes) | un retard par train, appliqué à tout le trajet ; une partie des trains seulement |
| `EUROSTAR` | `integration-storage.dm.eurostar.com/gtfs-prod/gtfs_rt_v2.bin` | retards par arrêt (sans heure : gare retrouvée par sa position dans le trajet, `board_sequence`), arrêts non desservis, **suppressions annoncées plusieurs semaines à l'avance** (visibles dans `/search` pour ces dates), messages voyageurs par train et par date. Au-delà de demain, seuls les trains supprimés et les arrêts non desservis sont gardés (retards et messages retirés) |
| `TRENITALIA` | ViaggiaTreno (`viaggiatreno.it/infomobilita/resteasy/viaggiatreno`, service d'info trafic de Trenitalia, sans conditions d'utilisation publiées) | Frecciarossa, Intercity, régionaux : heure réelle aux gares passées, heure prévue + retard actuel pour les suivantes, trains supprimés, arrêts supprimés. **Interrogé train par train** (pas de flux complet) : seulement les trains de `/search` qui partent dans les 2 h ou sont partis il y a moins de 12 h (2,5 s d'attente au plus, 4 requêtes simultanées), et ceux de `/realtime` du jour ; réponses gardées 1 min, train inconnu 10 min, panne 2 min |

L'API télécharge chaque flux en tâche de fond (une boucle par compagnie) et le garde en mémoire, à part du réseau
théorique, qui n'est jamais modifié. Les horaires théoriques restent dans les champs habituels ; le temps réel s'ajoute
dans des champs à part, **absents quand il n'y a pas d'information** (compagnie non suivie, train pas encore en
circulation ou absent du flux). Une gare sans heure dans le flux reçoit le dernier retard connu du train. Une avance
n'est jamais montrée (heure réelle = heure prévue). Si le flux d'une compagnie a plus de 10 minutes, il n'est plus
appliqué. `realtime.feeds` (dans `/health`, `/search`, `/realtime`) détaille l'état de chaque compagnie.

Dans `/search` :

```json
{
  "realtime": { "operators": ["SNCF", "NS", "RENFE"], "updated": "2026-11-08T15:46:27+01:00", "trains": 5125, "fresh": true, "feeds": { "SNCF": { ... }, "NS": { ... }, "RENFE": { ... } } },
  "journeys": [{
    "departure": "2026-11-07T18:11:00+01:00", "arrival": "2026-11-07T20:14:00+01:00",
    "realtime": { "status": "delayed", "departure": "2026-11-07T18:21:00+01:00", "arrival": "2026-11-07T20:29:00+01:00",
                  "delay_departure_min": 10, "delay_arrival_min": 15 },
    "legs": [{
      "type": "train", "train_number": "8593", "departure": "...", "arrival": "...",
      "realtime": { "status": "delayed", "departure": "...", "arrival": "...", "delay_departure_min": 10, "delay_arrival_min": 15,
                    "messages": ["Votre train est retardé. — Cause : difficultés lors de la formation du train ..."] },
      "stops": [{ "name": "Paris Montparnasse", "departure": "...18:11...", "real_departure": "...18:21..." }]
    }, {
      "type": "transfer", "connection_at_risk": true
    }]
  }]
}
```

- `legs[].realtime.status` : `on_time`, `delayed`, `cancelled` (train supprimé), `stop_skipped` (montée ou descente non desservie).
- `stops[]` : `real_arrival`, `real_departure`, `skipped` (arrêt non desservi).
- `board_sequence` (trajets en train) : position de la gare de montée dans le trajet du train (1 = départ). Sert à
  retrouver les arrêts du temps réel Eurostar, désignés par leur position ; `/realtime` renvoie `sequence` pour eux.
- Correspondance (`type: "transfer"`) : `connection_at_risk: true` si, avec les retards, il ne reste plus le temps
  minimal de changement (`min_transfer_min`) ou si l'un des deux trains est supprimé.
- `journeys[].realtime.status` (le plus grave l'emporte) : `on_time`, `delayed`, `connection_at_risk`, `disrupted`.

### `GET /realtime?trains=SNCF:8593:2026-11-07,NS:2757:2026-11-08,RENFE:5742:2026-11-08`

État de trains enregistrés (`OPERATEUR:NUMERO:DATE DE DÉPART DU TRAIN`) : `status` (`unknown`, `on_time`, `delayed`,
`cancelled`), `delay_max_min`, `messages` et, pour chaque arrêt, `station`, `scheduled_arrival` / `real_arrival`,
`scheduled_departure` / `real_departure`, `delay_min`, `skipped`. `unknown` : pas (encore) d'information.

## `GET /health`

État du service : période couverte par les horaires (`valid_from` / `valid_to`), date de compilation,
mémoire utilisée, statistiques de compilation, état du temps réel (`realtime`, `null` s'il est désactivé).

## Erreurs

Code HTTP 4xx avec `{ "error": "<code>", "detail": "<message en français>" }`. Codes possibles :
`unknown_origin`, `unknown_destination`, `same_place`, `bad_date`, `bad_time`, `date_out_of_range`.
