# Politique de sécurité

## Signaler une vulnérabilité

Ne publiez jamais une faille dans une issue, une pull request, une discussion
ou un message public.

Signalez-la en privé par le signalement privé de vulnérabilités de GitHub :
onglet **Security** du dépôt `qodbox/omega`, puis **Report a vulnerability**.
Si ce formulaire n'est pas disponible pour vous, contactez l'organisation
qodbox par un canal privé et demandez un contact sécurité ; n'envoyez aucun
détail technique avant d'avoir ce contact.

Indiquez si possible :

- la partie touchée (API Go, CLI, générateur `make:*`, kit `web:*`, console
  Swagger UI ou GraphiQL, serveur MCP) et la version ou le commit ;
- la configuration nécessaire (variables d'environnement, moteur de base de
  données, mode de découverte du schéma) ;
- les étapes pour reproduire, et l'impact constaté ou supposé ;
- une preuve de concept minimale, sans données réelles.

## Ce que nous faisons

- accusé de réception sous 3 jours ouvrés ;
- première évaluation (gravité, périmètre) sous 10 jours ouvrés ;
- correctif, test de non-régression, puis information du rapporteur ; la
  publication (avis de sécurité GitHub, entrée du `CHANGELOG.md`) se fait
  d'un commun accord une fois le correctif publié.

## Périmètre

Dans le périmètre, le code de ce dépôt et sa configuration par défaut :

- le framework Go (`internal/`, façade `omega.go`) : API REST, OpenAPI et
  GraphQL générées depuis le schéma, authentification JWT et OAuth, cookies et
  CSRF, policies, files d'attente, planificateur, événements, cache, mail,
  stockage, SSE et WebSocket, métriques Prometheus, facturation Stripe,
  conversion de devises ;
- la CLI `omega` (`cmd/omega`), dont les commandes de migration et le serveur
  MCP ;
- le code produit par les générateurs `make:*` et par `omega new` ;
- les consoles embarquées (Swagger UI, GraphiQL) telles que servies par
  Omega : en-têtes, politique de sécurité du contenu, contrôle d'accès ;
- les kits de démarrage `web:nuxt`, `web:react` et `web:next`
  (`cmd/omega/webkit`) : client d'API, gestion de session, en-têtes ;
- le `Dockerfile`, le `compose.yaml` et la CI du dépôt.

Hors périmètre :

- les applications construites sur Omega : leur code métier relève de leurs
  propres responsables (signalez au framework ce qui vient du framework) ;
- une configuration qui contredit la documentation (par exemple
  `API_DISCOVERY=all` en production, un `AUTH_SECRET` faible, des origines
  CORS trop larges, `API_DOCS_PUBLIC=true` sur une instance exposée) ;
- les instances de démonstration ou locales ;
- les attaques par déni de service volumétrique et l'ingénierie sociale ;
- les failles des dépendances et services tiers (Fiber, GORM, Stripe,
  fournisseurs OAuth, Swagger UI, GraphiQL, la BCE) qui relèvent de leurs
  propres programmes ; une mise à jour à faire chez nous reste bienvenue.

Merci de ne pas accéder à des données qui ne vous appartiennent pas, de ne
pas les modifier et de ne pas dégrader un service pendant vos tests.

## Versions maintenues

| Version | Correctifs de sécurité |
|---|---|
| dernière version de `main` | oui |
| dernière version publiée `v1.x` | oui |
| versions antérieures | non : mettez à jour |

## Licence

Omega est distribué sous licence MIT (voir `LICENSE`). Cette politique ne
modifie pas la licence et ne crée aucune garantie.
