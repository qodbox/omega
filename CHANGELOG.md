# Journal des modifications

Les entrées vont de la plus récente à la plus ancienne. La seule version
étiquetée dans le code est la 1.0.0 ; les livraisons suivantes sont regroupées
par date d'arrivée sur `main`.
Le format s'inspire de [Keep a Changelog](https://keepachangelog.com/fr/1.1.0/).

## Non publié

### Modifié
- Changement de contrat : `POST /auth/register` répond toujours 202 avec
  le même message, que l'adresse soit libre ou déjà prise, et n'ouvre plus
  de session (ni jetons ni cookies). Le client se connecte ensuite avec
  `/auth/login`. Une adresse déjà prise n'est ni dupliquée ni modifiée ;
  une charge invalide reste en 422. Les kits `web:*` enchaînent
  inscription puis connexion.

### Sécurité
- Connexion OAuth refusée quand le fournisseur ne confirme pas que
  l'adresse est vérifiée (GitHub est considéré comme vérifié) : même réponse
  403 qu'un compte existe ou non, aucun compte créé. Les fournisseurs dont
  le profil ne porte pas cette information (Microsoft Graph, GitLab,
  Facebook, LinkedIn) ne peuvent plus connecter personne.
- L'inscription ne révèle plus si une adresse a déjà un compte
  (énumération, RG-06.C3) : réponse identique, hachage bcrypt sur les
  deux chemins et durée minimale commune (`AUTH_REGISTER_FLOOR`, 750 ms).
- Go 1.26.12 et `golang.org/x/{crypto,net,sync,sys,text}` à jour : plus
  aucune faille atteinte selon govulncheck.
- Image Docker : base épinglée par empreinte, utilisateur non root
  (10001), sonde de santé `omega health`, licences tierces copiées dans
  `/licenses`.
- Quatre modules indirects inutilisés retirés (`go-chi/chi`,
  `gorilla/mux`, `gorilla/securecookie`, `gorilla/sessions`).
- CI sans droits par défaut, identifiants Git non conservés, outils
  épinglés ; Dependabot pour Go, Docker et les actions.
- Fichiers lus et écrits par la CLI, le stockage, les verrous de migration
  et la base de connaissances MCP confinés à leur dossier (`os.Root`),
  avec des droits restreints (0750 / 0600).
- Générateurs `make:*` et `new` : noms et modules validés avant toute
  écriture, stubs remplis par simple substitution (plus de moteur de
  template) ; `web:*` n'exécute que des commandes d'une liste fermée.
- En-têtes de sécurité et CSP sur toutes les réponses ; messages d'erreur
  GraphQL génériques ; découverte des tables désactivée par défaut hors
  développement, tables internes jamais publiées.
- Authentification : émetteur vérifié dans les jetons, rotation de la clé
  de signature (`AUTH_SECRET_PREVIOUS`), durée maximale de session,
  familles de jetons de rafraîchissement, état OAuth dans un cookie,
  protection CSRF de la connexion, limite des tentatives.
- Limiteur de débit partagé entre réplicas (table `rate_limits`).
- Journaux expurgés (mots de passe, jetons, DSN) ; métriques du worker
  protégées par jeton ou servies en boucle locale.
- Mail en TLS 1.2 minimum, délais bornés.

### Ajouté
- `SECURITY.md`, `THIRD_PARTY_NOTICES` (généré et vérifié en CI par
  `go run ./scripts/notices --check`), SBOM CycloneDX dans `docs/sbom/`.
- Procédures d'exploitation dans `docs/operations/` : déploiement et retour
  arrière, sauvegarde et restauration (archivage WAL, exercice PITR),
  alertes, incidents. Documentation des droits et des données personnelles
  dans `docs/security/`.
- `docs/ARCHITECTURE.md` et tests d'architecture (`tests/arch`).
- Journal d'audit (`audit_logs`) : créations, modifications et suppressions
  de comptes avec leur auteur, connexions réussies ou refusées (sans email
  ni mot de passe), purge après `audit.retention_days` (365 jours).
- Anonymisation quotidienne des comptes supprimés depuis plus de
  `AUTH_ANONYMIZE_AFTER_DAYS` jours (30 par défaut).
- Temps réel entre réplicas : bus PostgreSQL `LISTEN/NOTIFY`
  (`BROADCAST_BUS`, `BROADCAST_CHANNEL`), messages limités à 7 000 octets ;
  SQLite et MySQL restent sur une seule réplica.
- Jauge `omega_queue_store_up`, nouvelle tentative du worker avec attente
  croissante.

### Corrigé
- Webhooks Stripe appliqués dans l'ordre des événements
  (`stripe_event_at`) ; clés étrangères entre utilisateur, client et
  abonnement de facturation.
- Un email libéré par un compte supprimé peut être réutilisé (index unique
  sur les comptes actifs seulement).
- Conversion de devises selon les décimales de chaque monnaie
  (10 EUR = 1 600 JPY, et non 16) ; taux récupérés une seule fois, servis
  périmés pendant la revalidation.
- SQLite : WAL, attente sur verrou et clés étrangères activés ; les
  transactions d'écriture d'un processus passent par une file d'attente,
  plus d'erreur `SQLITE_BUSY` sous forte concurrence.
- Planificateur : tâches quotidiennes justes aux changements d'heure.
- Cache : une construction qui panique ne bloque plus les appels suivants.
- `make:migration` n'a plus de raccourci `-f` pour `--force` : `-f` reste
  réservé à `--factory` sur tous les générateurs.

## 2026-11-02

### Sécurité
- Transport par cookies avec CSRF, détection de réutilisation des jetons de
  rafraîchissement, versions de jetons.
- En-têtes de sécurité, CORS générique refusé avec identifiants.
- Métriques, documentation et introspection GraphQL protégées.
- Corps des webhooks bornés, fenêtre de rejeu limitée.

### Ajouté
- Modes de découverte, options de ressource, propriété des lignes.
- Planificateur : chaque tâche ne tourne qu'une fois entre réplicas.

### Corrigé
- File d'attente : réservation après obtention d'un créneau, `SKIP LOCKED`,
  arrêt propre.
- Migrations verrouillées, commandes destructrices protégées en production.

## 2026-10-30

### Modifié
- Passage à Fiber v3 et aux dernières dépendances stables ; générateurs et
  modèles frontend mis à jour.

## 2026-10-01

### Sécurité
- Dix failles atteintes corrigées ; CI bloquante sur govulncheck, actions
  épinglées par SHA.
- GraphQL servait toutes les tables sans passer par les policies : corrigé.

## 2026-08-27

### Ajouté
- Abonnements Stripe avec webhooks signés et idempotents.
- Montants lisibles dans la devise de son choix.

## 1.0.0 — 2026-08-26

Première version publique.
