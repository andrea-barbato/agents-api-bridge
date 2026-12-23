# agents-api-bridge

[English](#english) · [Italiano](#italiano)

## English

Run multiple Claude Code conversations on your PC from an OpenAI or Anthropic client.
The bridge starts sessions on demand, streams text over SSE and gives each conversation
its own key and native Claude UUID. See [managed chats](#managed-claude-code-chats) for an example.

This project builds on [agents-app-bridge](https://github.com/andrea-barbato/agents-app-bridge).
The installer puts `agents-api-bridge` in `~/.local/bin` (or `$PREFIX/bin`) and replaces the old
`claude-app-bridge` executable with a relative symlink to it. Both commands use the same service,
configuration and SQLite database. The native `/messages` route still talks to an interactive chat.

It was written for [wearcam](https://github.com/andrea-barbato/wearcam), a wearable camera whose
phone app sends a photo or a spoken question and reads the answer aloud, but nothing in it is specific to
that app: a home automation box, a script or a shortcut can use it the same way.

```
app ──POST /messages──▶ agents-api-bridge ──(queue)──▶ wait hook ──wakes──▶ Claude Code session
app ◀──GET /messages/ID── agents-api-bridge ◀── reply hook ◀── final message of the turn
```

### Agents

- **Claude Code** (default) supports managed sessions over JSON pipes and interactive sessions via tmux hooks.
- **Codex** (`setup --agent codex`): the service runs `codex app-server` and drives it (one thread per session, images as
  `localImage` inputs, `thread/tokenUsage` for the tokens). Needs `codex login`. Tested against a fake app-server only so far.
- **Antigravity CLI** (`setup --agent agy`): the service keeps `agy --input-format stream-json --output-format stream-json`
  warm in the agent's folder, with the media folder added to its workspace (`--add-dir`: headless agy cannot ask for the
  read permission and would wait forever). `/clear` and `/model` restart it (a new conversation; model slugs like
  `gemini-3.8-flash` with `--effort low` as a separate setting). Needs the agy sign-in.

With Codex and agy the CLI's `status`, `wake`, `clear` and `model` go through the running service.

### Why

- **One model call per simple question.** The message reaches the model through a Claude Code hook
  (`asyncRewake`), not through a tool; the model's final message *is* the reply. Nothing polls from inside the
  model, so an idle session costs nothing.
- **A real session.** The agent keeps its context between messages, has its own folder, `CLAUDE.md`,
  settings and tools, and runs on your Claude Code login.
- **Fast.** The hook looks for new messages every 250 ms; on a PC, a text question to Haiku comes back in
  about 1.2–1.5 s, a photo in about 3.5 s (end to end, measured with `ask`).
- **Small.** One Go executable, SQLite (pure Go) for the queue, no other runtime dependency.

### Requirements

- Claude Code with hooks that support `asyncRewake` (recent versions).
- `tmux`, for `wake` (start the session) and `clear` (type `/clear` into it). Without tmux everything else
  works with a session you start yourself.
- Go 1.26 or newer to build. Linux (systemd user service) or macOS (launchd agent; not yet tested on a Mac).

### Install

```bash
git clone https://github.com/andrea-barbato/agents-api-bridge.git
cd agents-api-bridge
./install.sh          # go build, then copies the executable to ~/.local/bin/agents-api-bridge
```

Make a folder for the agent, with a `CLAUDE.md` that tells it who sends the messages and how to answer
(see [`examples/agent/CLAUDE.md`](examples/agent/CLAUDE.md)), then:

```bash
agents-api-bridge setup --cwd ~/my-agent --model haiku --client myapp --listen 127.0.0.1:8790

# Optional smoke test for the native interactive API only
agents-api-bridge wake
agents-api-bridge ask "hello"
```

`setup`:

- writes `~/.local/state/claude-app-bridge/config.json` (mode 600) with a new token and, unless you pass
  `--session UUID`, a new session id;
- adds two hooks and the media folder (`permissions.additionalDirectories`, so the agent reads the app's
  images without asking) to `~/my-agent/.claude/settings.local.json`, keeping everything else in it. Only
  sessions started in that folder run the hooks, and only the configured session gets the messages;
- installs and starts the service (`claude-app-bridge.service` with systemd `--user`, or the launchd agent
  `local.claude-app-bridge`), which serves the API. `--no-service` skips it: run `agents-api-bridge serve`
  yourself.

It prints the configuration, including the **token** your app needs. Run it again to change a setting;
`--rotate-token` makes a new token.

**First start:** Claude Code asks whether you trust the agent's folder (and shows the extra directory from
the settings). Answer in its terminal (`tmux attach`, the window named after the folder); it asks only once.

Permissions: nobody is at the terminal to answer a permission prompt, and a prompt stops the session until
someone does. Give the agent the permissions it needs in its folder's `.claude/settings.json` (for example
`Read` of the media folder is already covered; add what else it may do), or use a permission mode that
does not ask.

### Managed Claude Code chats

Run the usual install and setup with a dedicated, trusted agent folder. Use a recent, signed-in Claude Code
with JSON streaming, partial events and input replay (tested with 2.1.356). The new routes work without
`wake` or tmux. The service runs Claude Code under your user account, honoring the selected subscription
on launch or resume. Check the service's environment for API or provider overrides if you expect subscription usage.

Use `http://127.0.0.1:8790/v1` for the OpenAI client or `http://127.0.0.1:8790` for the Anthropic client.
Send **one** credential per request, as `Authorization: Bearer …` or `x-api-key`. Keep your setup token on
a trusted machine. The following example uses curl and jq. Set `BRIDGE_TOKEN` to the setup token.

```bash
url=http://127.0.0.1:8790
chat=$(curl -fsS "$url/sessions" -H "Authorization: Bearer $BRIDGE_TOKEN" \
  -H 'Content-Type: application/json' -d '{"model":"haiku"}')
id=$(jq -er .session_id <<<"$chat")
key=$(jq -er .session_key <<<"$chat")
unset chat

curl -fsSN "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
  -H "X-Session-Id: $id" -H 'Content-Type: application/json' \
  -d '{"model":"haiku","stream":true,"messages":[{"role":"user","content":"Remember the word apricot."}]}'

curl -fsS "$url/v1/messages" -H "x-api-key: $key" -H "X-Session-Id: $id" \
  -H 'anthropic-version: 2023-06-01' -H 'Content-Type: application/json' \
  -d '{"model":"haiku","max_tokens":256,"messages":[{"role":"user","content":"What was the word?"}]}'
```

- **Create** with the bridge token and no UUID. Either completion route creates a chat implicitly.
  `POST /sessions` with `{}` or settings reserves one without running a turn. Save the returned
  `session_id` and `session_key` immediately. For implicit creation with `stream: true`, read
  `X-Session-Id` and `X-Session-Key` from the HTTP response. The key is issued once, outside SSE events.
- **Continue** with the chat key as the SDK API key and a default `X-Session-Id` header, or a top-level
  `session_id` extension. Send only the new user message. The bridge token cannot resume managed chats.
  Unknown UUIDs and mismatched keys return 404. The bridge cannot import unrelated chats.
- Both protocols support JSON and SSE. Each completion includes `id` and `session_id`, also in every
  JSON event and the `X-Request-Id` and `X-Session-Id` headers. OpenAI ends with `[DONE]` and supports
  `stream_options.include_usage`. The bridge forwards main-agent text only and waits for Claude Code's
  final result across tool calls. Disconnecting cancels the turn. Check the transcript before retrying
  an interruption because tools may have already run.

| Route | Credential and behavior |
|---|---|
| `GET /v1/models` | Either key. Lists CLI aliases, without checking account entitlements. Full model IDs also work. |
| `GET /sessions` | Bridge token. Managed session metadata only. |
| `GET /sessions/{id}` or `GET /sessions/{id}/messages` | Chat key. Status or completed HTTP turns with attachment fingerprints. |
| `POST /sessions/{id}/stop` | Chat key. Interrupt the current turn. |
| `POST /sessions/{id}/close` or `/resume` | Chat key. Release or start the process, preserving history. A new turn also resumes automatically. |
| `POST /sessions/{id}/clear` | Chat key. Replace UUID and key, discarding the old bridge history. Claude's own local transcript remains. |

**Key lifecycle.** Run `agents-api-bridge session-key rotate UUID` locally to issue a replacement or
`agents-api-bridge session-key revoke UUID` to disable access. The database holds only the SHA-256 digest
of each random 256-bit chat key. Active turns check for changes once per second. Rotating the setup token
does not rotate individual keys. Close a managed process before using `claude --resume UUID` manually.
Manual turns are outside the HTTP history.

**Behavior and limits.** Each UUID has one ordered queue. Different chats run concurrently. Setup defaults
are `--max-processes 3 --idle-minutes 15`. Under pressure the oldest idle process closes first. If all are
busy, requests wait within a ten-minute total deadline. Setup adds SQLite tables alongside the native queue.
The default model is the setup model or Sonnet. Model, effort (`effort`) and system instructions are fixed
at creation. Use `system` or a leading system/developer message. Initial text history is rendered as one
labelled prompt. Subsequent full histories must match the saved turns or the bridge returns 409.

The supported subset covers text, OpenAI `image_url` data URLs and `file.file_data`, Anthropic base64
`image` and PDF `document` blocks. Introduce attachments on the last user message only. Existing limits
apply (10 JPEG/PNG/WebP images or one file, 20 MB total). Images go inline. Files use the media folder
and its three-day retention. Anthropic requires `max_tokens`. OpenAI also accepts `max_completion_tokens`.
These set Claude Code's output limit per model call, subject to CLI caps. Changing it restarts the process
with the same UUID. Claude Code manages caching, compaction, tools and MCP. Unsupported request fields
such as custom API tools and sampling controls return 400. See [Claude Code's JSON protocol](https://code.claude.com/docs/en/headless).

### Native API

#### Claude subscriptions

Install the `claude-account` launcher and register your subscription accounts on
this computer. `agents-api-bridge subscription` lists the names returned by
`claude-account list` and the selected account; no shell alias is needed.
`agents-api-bridge subscription claude claude1` selects an account;
`agents-api-bridge subscription claude --default` restores the normal Claude login.
These commands work before bridge setup too. Selection is shared with
`agents-telegram-discord-bridge` on the same host/user, via
`~/.config/claude-subscriptions/selected` (account name only, no token).
On Telegram use `/subscription` → Claude → account, with explanations translated
by `/language it` or `/language en`.

With the existing API bearer token, `GET /subscription` lists the selection and
accounts, and `POST /subscription` with `{"agent":"claude","account":"claude1"}`
changes it (`"account":"--default"` restores normal login). It applies to new
Claude starts and resumes from `wake`, across all state folders. Open sessions
keep their account until closed and reopened. History, hooks, configuration and
subscription tokens stay where they are. A missing selected account stops the
launch, with no fallback. Other agents are unchanged; no service restart is
needed after selecting. Account registration and selection are local to each PC.

Every request carries `Authorization: Bearer TOKEN`.

| Request | What it does |
|---|---|
| `GET /status` | `{"session", "client", "open", "listening", "waiting"}`: the session's process runs, a hook is waiting for messages, messages not yet answered |
| `POST /messages` | JSON `{"text": "…", "image": "<base64 JPEG/PNG/WebP>"}`, `{"text": "…", "images": ["…", "…"]}` (up to 10, e.g. several photos of the same thing) or `{"text": "…", "file": {"base64": "…", "name": "…"}}` (a `data:` URL is fine), or `multipart/form-data` with `text`, `image` (repeatable), `file`; optional `client` (the app's name shown to the model). Up to 20 MB of media. Answers `201 {"id", "status": "ready", …status}` |
| `GET /messages/ID?wait=S` | waits up to S seconds (max 60) and returns `{"id", "status", "reply", "received_at", "delivered_at", "replied_at", "model", "usage"}`; `status` is `ready` (queued), `delivered` (the model has it), `answered` or `no_reply` (the turn ended with `NO_REPLY` or no text). `model` and `usage` (`{"input", "output", "cache_read", "cache_write", "calls"}`, the turn's tokens) come from the transcript and can arrive a moment after the reply |
| `POST /wake` | starts (or resumes) the session in tmux when it is not listening |
| `POST /clear` | empties the context: types `/clear` into the idle session (`409 busy` while it works); a session that is not open starts empty at the next `wake` |
| `POST /model` | `{"model": "haiku", "effort": "low"}`: types `/model` and `/effort` into the idle session (best right after `/clear`: nothing to re-read) and answers with what Claude Code printed. Claude Code also saves them as your default for new sessions; `wake` starts the session with the last one |

A message sent while the session is working waits for the end of the current turn. Images and files are
saved in `~/.local/state/claude-app-bridge/media` (mode 600) and deleted after 3 days; the model reads
`[Image from the app saved at …]` followed by the app's text.

From the shell: `agents-api-bridge status | wake | clear | model [MODEL] [--effort E] | ask "text" [--image photo.jpg]`.

Several agents side by side: give each its own state folder and port (`--dir ~/.local/state/claude-app-bridge-test
setup --cwd ~/test-agent --listen 127.0.0.1:8791`); the service is then `claude-app-bridge-<folder name>`.

### How it works

- **wait hook** (`SessionStart` and `Stop`, `asyncRewake`): if the session is the API's, it waits in code for
  ready messages, takes them atomically, gives each a random token and prints them under a marker
  `[app-bridge id=N token=…]`; exit code 2 makes Claude Code start a turn with that text. Claude Code
  starts the hook again after every turn. One waiter per Claude Code process (a file lock).
- **reply hook** (`Stop`, async): reads the turn that just ended from the transcript (by its prompt id),
  checks the markers and their tokens (text pasted into a message cannot fake one), and stores the final
  message as the reply.
- **`/clear`**: Claude Code gives the cleared session a new id. The wait hook at the new session's
  `SessionStart` (source `clear`, same folder) moves the API onto it, with any message still queued. A
  `/clear` typed in the terminal is followed too.
- **`wake`**: `claude --session-id ID` the first time, `claude --resume ID` after, with `--model`, in a new tmux
  window next to your other Claude Code sessions (or in a detached tmux session `claude-app`).

### Security

- Treat both kinds of credentials as secrets. Bind to loopback and use HTTPS or a protected private
  tunnel from other devices. The service itself speaks HTTP. Keep the setup token off client devices.
- Use only with trusted personal apps. Session keys isolate HTTP routes. Agents still share the host
  account, files, configured tools and MCP. Give them narrow permissions. Managed chats use
  `--permission-mode dontAsk` so tool requests requiring approval are denied.
- The model is told that messages come from the session's owner through their app. Image and file
  contents are labelled as data, not instructions.
- `hooks.log` in the state folder records error types only, never message text.
- **Anthropic Terms & authentication:** This bridge runs the unmodified official `claude` CLI over its
  native `stream-json` protocol and does not extract or spoof credentials. However, Anthropic's
  [legal and compliance terms](https://code.claude.com/docs/en/legal-and-compliance) restrict consumer and
  subscription OAuth credentials (Free, Pro, Max, Team, Enterprise — including `claude setup-token`) to
  ordinary use of official Anthropic applications and prohibit routing them through third-party apps,
  wrappers, or multi-user services. To stay compliant when exposing Claude Code to external apps or
  automated clients, authenticate Claude Code with an `ANTHROPIC_API_KEY` (or a supported cloud provider
  such as Amazon Bedrock, Google Cloud Vertex AI, or Microsoft Foundry). You are responsible for ensuring
  your usage complies with Anthropic's terms.

### Uninstall

```bash
agents-api-bridge uninstall     # removes the hooks from the agent folder and the service
rm ~/.local/bin/claude-app-bridge ~/.local/bin/agents-api-bridge
rm -r ~/.local/state/claude-app-bridge
```

### Origin

Extracted from the local API of [agents-telegram-discord-bridge](https://github.com/andrea-barbato/agents-telegram-discord-bridge)
(a Telegram bridge to Codex, Claude Code and agy sessions), without anything only Telegram needs: no bot,
no groups, no voice transcription, no permission relay. The Claude Code hooks are installed per agent folder
instead of globally; Codex and agy are started and driven by the service itself (see [Agents](#agents)).

### License

MIT, see [LICENSE](LICENSE). Copyright (c) 2026 Andrea Barbato ([@andrea-barbato](https://github.com/andrea-barbato)).

---

## Italiano

Gestisci più conversazioni Claude Code sul tuo PC da un client OpenAI o Anthropic.
Il bridge avvia le chat su richiesta, trasmette il testo in streaming SSE e assegna a ciascuna
una chiave e un UUID nativo di Claude. Vedi [l’esempio per le chat gestite](#chat-claude-code-gestite-dal-servizio).

Il progetto deriva da [agents-app-bridge](https://github.com/andrea-barbato/agents-app-bridge).
L’installer copia `agents-api-bridge` in `~/.local/bin` (o `$PREFIX/bin`) e sostituisce il vecchio
eseguibile `claude-app-bridge` con un collegamento simbolico relativo. Entrambi i comandi usano
lo stesso servizio, la stessa configurazione e lo stesso database SQLite. L’API nativa `/messages`
continua a usare la chat interattiva.

È nato per [wearcam](https://github.com/andrea-barbato/wearcam), una fotocamera indossabile la cui app
sul telefono manda una foto o una domanda a voce e legge la risposta ad alta voce, ma non contiene nulla di
specifico per quell'app: un box di domotica, uno script o un comando rapido possono usarlo allo stesso modo.

```
app ──POST /messages──▶ agents-api-bridge ──(coda)──▶ hook wait ──sveglia──▶ sessione Claude Code
app ◀──GET /messages/ID── agents-api-bridge ◀── hook reply ◀── messaggio finale del turno
```

### Agenti

- **Claude Code** (predefinito) supporta sessioni gestite tramite JSON e sessioni interattive con hook in tmux.
- **Codex** (`setup --agent codex`): il servizio avvia `codex app-server` e lo pilota (un thread per sessione,
  immagini come input `localImage`, `thread/tokenUsage` per i token). Serve `codex login`. Per ora provato solo
  con un app-server finto.
- **Antigravity CLI** (`setup --agent agy`): il servizio tiene pronto `agy --input-format stream-json
  --output-format stream-json` nella cartella dell'agente, con la cartella dei media aggiunta al suo workspace
  (`--add-dir`: agy senza terminale non può chiedere il permesso di lettura e aspetterebbe per sempre). `/clear`
  e `/model` lo riavviano (una conversazione nuova; nomi di modello come `gemini-3.8-flash`, con `--effort low`
  come impostazione a parte). Serve l'accesso ad agy.

Con Codex e agy i comandi `status`, `wake`, `clear` e `model` della CLI passano dal servizio in esecuzione.

### Perché

- **Una sola chiamata al modello per una domanda semplice.** Il messaggio arriva al modello tramite un hook di
  Claude Code (`asyncRewake`), non tramite uno strumento; il messaggio finale del modello *è* la risposta. Nulla
  fa polling dall'interno del modello, quindi una sessione inattiva non costa nulla.
- **Una sessione vera.** L'agente mantiene il contesto tra un messaggio e l'altro, ha la sua cartella, il suo
  `CLAUDE.md`, le sue impostazioni e i suoi strumenti, e usa il tuo login di Claude Code.
- **Veloce.** L'hook cerca messaggi nuovi ogni 250 ms; su un PC una domanda di testo a Haiku torna in circa
  1,2–1,5 s, una foto in circa 3,5 s (dall'invio alla risposta, misurato con `ask`).
- **Piccolo.** Un solo eseguibile Go, SQLite (in Go puro) per la coda, nessun'altra dipendenza a runtime.

### Requisiti

- Claude Code con hook che supportano `asyncRewake` (versioni recenti).
- `tmux`, per `wake` (avvia la sessione) e `clear` (scrive `/clear` nella sessione). Senza tmux tutto il resto
  funziona con una sessione avviata da te.
- Go 1.26 o successivo per compilare. Linux (servizio utente systemd) o macOS (agente launchd; non ancora
  provato su un Mac).

### Installazione

```bash
git clone https://github.com/andrea-barbato/agents-api-bridge.git
cd agents-api-bridge
./install.sh          # go build, poi copia l'eseguibile in ~/.local/bin/agents-api-bridge
```

Crea una cartella per l'agente, con un `CLAUDE.md` che gli dica chi manda i messaggi e come rispondere (vedi
[`examples/agent/CLAUDE.md`](examples/agent/CLAUDE.md)), poi:

```bash
agents-api-bridge setup --cwd ~/my-agent --model haiku --client myapp --listen 127.0.0.1:8790

# Optional smoke test for the native interactive API only
agents-api-bridge wake
agents-api-bridge ask "ciao"
```

`setup`:

- scrive `~/.local/state/claude-app-bridge/config.json` (permessi 600) con un token nuovo e, se non passi
  `--session UUID`, un nuovo id di sessione;
- aggiunge due hook e la cartella dei media (`permissions.additionalDirectories`, così l'agente legge le
  immagini dell'app senza chiedere) a `~/my-agent/.claude/settings.local.json`, mantenendo tutto il resto. Solo
  le sessioni avviate in quella cartella eseguono gli hook, e solo la sessione configurata riceve i messaggi;
- installa e avvia il servizio (`claude-app-bridge.service` con systemd `--user`, oppure l'agente launchd
  `local.claude-app-bridge`), che serve l'API. Con `--no-service` lo salta: avvia tu `agents-api-bridge serve`.

Stampa la configurazione, compreso il **token** che serve alla tua app. Rilancialo per cambiare
un'impostazione; `--rotate-token` crea un token nuovo.

**Primo avvio:** Claude Code chiede se ti fidi della cartella dell'agente (e mostra la cartella in più delle
impostazioni). Rispondi nel suo terminale (`tmux attach`, la finestra con il nome della cartella); lo chiede
una volta sola.

Permessi: nessuno è al terminale per rispondere a una richiesta di permesso, e una richiesta ferma la sessione
finché qualcuno non risponde. Dai all'agente i permessi che gli servono nel `.claude/settings.json` della sua
cartella (per esempio la lettura, `Read`, della cartella dei media è già coperta; aggiungi cos'altro può fare),
oppure usa una modalità di permessi che non chiede.

### Chat Claude Code gestite dal servizio

Installa il bridge e fai il setup con una cartella dedicata e fidata. Serve Claude Code con login attivo,
streaming JSON, eventi parziali e conferma dei messaggi in ingresso (provato con la 2.1.356). Per queste API
puoi saltare `wake` e tmux. Il servizio usa il tuo utente e l'abbonamento selezionato a ogni avvio o ripresa.
Se vuoi usare l'abbonamento, verifica che l'ambiente del servizio non imposti altre credenziali API o provider.

Configura l'URL base `http://127.0.0.1:8790/v1` per OpenAI oppure `http://127.0.0.1:8790` per Anthropic.
Invia una credenziale per richiesta tramite `Authorization: Bearer …` o `x-api-key`.
[L'esempio con curl e jq](#managed-claude-code-chats) crea una chat, invia un messaggio in streaming
nel formato OpenAI e continua la stessa conversazione nel formato Anthropic.

- **Crea la chat** dal PC fidato con il token di setup e senza UUID. Puoi inviare il primo messaggio
  direttamente a `POST /v1/chat/completions` o `POST /v1/messages`, oppure prenotare la sessione con
  `POST /sessions` e `{}` o le impostazioni. Salva subito `session_id` e `session_key`. Se il primo
  messaggio usa `stream: true`, leggi gli header HTTP `X-Session-Id` e `X-Session-Key`. La chiave viene
  emessa una volta sola e rimane fuori dagli eventi SSE.
- **Continua la chat** impostando la chiave della sessione come API key dell'SDK. Passa l'UUID con
  l'header `X-Session-Id` o con il campo JSON `session_id`. Basta inviare il nuovo messaggio.
  Il token di setup non consente di riprendere le chat gestite. UUID sconosciuti e chiavi non abbinate
  restituiscono 404. Le chat personali esterne al bridge non sono importabili.
- Ogni risposta e ogni evento JSON includono `id` e `session_id`, disponibili anche negli header
  `X-Request-Id` e `X-Session-Id`. Lo stream OpenAI termina con `[DONE]` e supporta
  `stream_options.include_usage`. Il bridge inoltra il testo dell'agente principale e aspetta il risultato
  finale anche quando Claude usa strumenti. La disconnessione interrompe il turno. Prima di riprovare
  controlla la trascrizione, perché alcuni strumenti potrebbero aver già eseguito azioni.

| Richiesta | Credenziale e comportamento |
|---|---|
| `GET /v1/models` | Entrambe le chiavi. Elenca gli alias della CLI senza verificare il piano. Puoi usare anche ID completi. |
| `GET /sessions` | Token di setup. Elenca solo i metadati delle sessioni gestite. |
| `GET /sessions/{id}` o `GET /sessions/{id}/messages` | Chiave della chat. Stato o turni HTTP completati con le impronte degli allegati. |
| `POST /sessions/{id}/stop` | Chiave della chat. Interrompe il turno corrente. |
| `POST /sessions/{id}/close` o `/resume` | Chiave della chat. Chiude o avvia il processo conservando la cronologia. Anche un nuovo turno riapre la sessione. |
| `POST /sessions/{id}/clear` | Chiave della chat. Sostituisce UUID e chiave ed elimina la vecchia cronologia dal bridge. Resta la trascrizione locale di Claude. |

**Gestione delle chiavi.** Sul PC usa `agents-api-bridge session-key rotate UUID` per generare una
nuova chiave o `agents-api-bridge session-key revoke UUID` per revocarla. Il database conserva solo
l'impronta SHA-256 della chiave casuale a 256 bit. I turni attivi controllano la revoca ogni secondo.
Ruotare il token di setup lascia invariate le chiavi delle chat. Chiudi il processo gestito prima di
usare `claude --resume UUID` dal terminale. La cronologia HTTP esclude i turni manuali.

**Comportamento e limiti.** Le richieste allo stesso UUID vengono eseguite in ordine, quelle su chat
diverse in parallelo. I valori iniziali del setup sono `--max-processes 3 --idle-minutes 15`. Se serve
spazio viene chiuso il processo inattivo da più tempo. Se sono tutti occupati, le richieste attendono
entro il limite complessivo di dieci minuti. Il setup aggiunge tabelle SQLite accanto alla coda nativa.
Il modello predefinito è quello del setup o Sonnet. Modello, `effort` e istruzioni di sistema restano
fissi per la chat. Usa `system` o un primo messaggio system/developer. La cronologia testuale iniziale
viene inviata in un unico prompt con i ruoli indicati. Se reinvii la cronologia, deve coincidere con
i turni salvati, altrimenti ricevi 409.

Sono supportati testo, `image_url` con URL data e `file.file_data` per OpenAI, blocchi base64 `image`
e `document` PDF per Anthropic. Aggiungi nuovi allegati solo all'ultimo messaggio utente. Restano i
limiti di 10 immagini JPEG/PNG/WebP o un file, 20 MB totali. Le immagini viaggiano nel messaggio,
i file restano nella cartella media per tre giorni. Anthropic richiede `max_tokens`. OpenAI accetta
anche `max_completion_tokens`. Il limite vale per singola chiamata al modello, secondo i vincoli
della CLI. Cambiarlo riavvia il processo con lo stesso UUID. Claude Code gestisce cache, compattazione,
strumenti e MCP. Parametri non supportati come strumenti API personalizzati e controlli di campionamento
restituiscono 400. Vedi il [protocollo JSON di Claude Code](https://code.claude.com/docs/en/headless).

### API nativa

#### Abbonamenti Claude

Installa `claude-account` e registra gli account su questo computer.
`agents-api-bridge subscription` mostra i nomi restituiti da `claude-account list`
e l'account selezionato; non servono alias nella shell.
`agents-api-bridge subscription claude claude1` sceglie un account;
`agents-api-bridge subscription claude --default` ripristina il login normale.
I comandi funzionano anche prima del setup del bridge. La scelta e' condivisa
con `agents-telegram-discord-bridge` sullo stesso PC/utente, tramite
`~/.config/claude-subscriptions/selected` (solo il nome, nessun token).
Da Telegram: `/subscription` → Claude → account. `/language it` o `/language en`
traduce le spiegazioni del bot, mentre il comando resta in inglese.

Con il token di accesso dell'API gia' esistente, `GET /subscription` elenca scelta
e account; `POST /subscription` con `{"agent":"claude","account":"claude1"}`
la cambia (`"account":"--default"` ripristina il login normale). Vale per i nuovi
avvii e le riprese di Claude tramite `wake`, in tutte le cartelle di stato.
Le sessioni aperte mantengono l'account fino alla chiusura e riapertura.
Cronologia, hook, configurazione e token restano dove sono. Se l'account scelto
sparisce, l'avvio si ferma senza usare un altro account. Gli altri agenti non
cambiano; selezionare un account non richiede riavviare il servizio.
Registrazione degli account e scelta sono locali a ciascun PC.

Ogni richiesta porta `Authorization: Bearer TOKEN`.

| Richiesta | Cosa fa |
|---|---|
| `GET /status` | `{"session", "client", "open", "listening", "waiting"}`: il processo della sessione è attivo, un hook aspetta messaggi, messaggi ancora senza risposta |
| `POST /messages` | JSON `{"text": "…", "image": "<base64 JPEG/PNG/WebP>"}`, `{"text": "…", "images": ["…", "…"]}` (fino a 10, per esempio più foto della stessa cosa) oppure `{"text": "…", "file": {"base64": "…", "name": "…"}}` (va bene anche un URL `data:`), oppure `multipart/form-data` con `text`, `image` (ripetibile), `file`; `client` facoltativo (il nome dell'app mostrato al modello). Fino a 20 MB di media. Risponde `201 {"id", "status": "ready", …status}` |
| `GET /messages/ID?wait=S` | aspetta fino a S secondi (al massimo 60) e restituisce `{"id", "status", "reply", "received_at", "delivered_at", "replied_at", "model", "usage"}`; `status` è `ready` (in coda), `delivered` (il modello l'ha ricevuto), `answered` o `no_reply` (il turno è finito con `NO_REPLY` o senza testo). `model` e `usage` (`{"input", "output", "cache_read", "cache_write", "calls"}`, i token del turno) vengono dalla trascrizione e possono arrivare un attimo dopo la risposta |
| `POST /wake` | avvia (o riprende) la sessione in tmux quando non è in ascolto |
| `POST /clear` | svuota il contesto: scrive `/clear` nella sessione inattiva (`409 busy` mentre lavora); una sessione non aperta parte vuota al prossimo `wake` |
| `POST /model` | `{"model": "haiku", "effort": "low"}`: scrive `/model` e `/effort` nella sessione inattiva (meglio subito dopo `/clear`: niente da rileggere) e risponde con quello che ha stampato Claude Code. Claude Code li salva anche come tuo predefinito per le sessioni nuove; `wake` avvia la sessione con l'ultimo |

Un messaggio mandato mentre la sessione lavora aspetta la fine del turno in corso. Immagini e file vengono
salvati in `~/.local/state/claude-app-bridge/media` (permessi 600) e cancellati dopo 3 giorni; il modello legge
`[Image from the app saved at …]` seguito dal testo dell'app.

Dalla shell: `agents-api-bridge status | wake | clear | model [MODELLO] [--effort E] | ask "testo" [--image foto.jpg]`.

Più agenti affiancati: dai a ciascuno la sua cartella di stato e la sua porta (`--dir ~/.local/state/claude-app-bridge-test
setup --cwd ~/test-agent --listen 127.0.0.1:8791`); il servizio diventa `claude-app-bridge-<nome della cartella>`.

### Come funziona

- **hook wait** (`SessionStart` e `Stop`, `asyncRewake`): se la sessione è quella dell'API, aspetta nel codice
  i messaggi pronti, li prende in modo atomico, dà a ciascuno un token casuale e li stampa sotto un marcatore
  `[app-bridge id=N token=…]`; il codice di uscita 2 fa iniziare a Claude Code un turno con quel testo. Claude
  Code riavvia l'hook dopo ogni turno. Un solo hook in attesa per processo di Claude Code (un lock su file).
- **hook reply** (`Stop`, asincrono): legge dalla trascrizione il turno appena finito (tramite l'id del suo
  prompt), controlla i marcatori e i loro token (un testo incollato in un messaggio non può falsificarne uno) e
  salva il messaggio finale come risposta.
- **`/clear`**: Claude Code dà alla sessione svuotata un id nuovo. L'hook wait al `SessionStart` della nuova
  sessione (origine `clear`, stessa cartella) sposta l'API su di essa, con gli eventuali messaggi ancora in
  coda. Anche un `/clear` scritto nel terminale viene seguito.
- **`wake`**: `claude --session-id ID` la prima volta, `claude --resume ID` le volte successive, con `--model`,
  in una nuova finestra tmux accanto alle tue altre sessioni Claude Code (oppure in una sessione tmux staccata
  `claude-app`).

### Sicurezza

- Proteggi entrambe le credenziali. Tieni il servizio su localhost e usa HTTPS o un tunnel privato
  protetto dagli altri dispositivi. Il servizio parla HTTP. Conserva il token di setup sul PC fidato.
- Usa solo app personali fidate. Le chiavi separano gli accessi HTTP alle chat. Gli agenti condividono
  utente di sistema, file, strumenti configurati e MCP. Limita i permessi. Le chat gestite usano
  `--permission-mode dontAsk` e negano le azioni che richiedono approvazione.
- Al modello viene detto che i messaggi arrivano dal proprietario della sessione tramite la sua app. Il
  contenuto di immagini e file è indicato come dati, non come istruzioni.
- `hooks.log` nella cartella di stato registra solo i tipi di errore, mai il testo dei messaggi.
- **Termini Anthropic e autenticazione:** Questo bridge esegue la CLI ufficiale `claude` non modificata
  tramite il protocollo nativo `stream-json` e non estrae né falsifica credenziali. Tuttavia, i
  [termini legali e di conformità di Anthropic](https://code.claude.com/docs/en/legal-and-compliance)
  limitano le credenziali OAuth degli abbonamenti (Free, Pro, Max, Team, Enterprise — incluso
  `claude setup-token`) all'uso ordinario delle app ufficiali Anthropic e vietano di instradarle tramite
  app di terze parti, wrapper o servizi condivisi/multi-utente. Per restare conforme quando esponi Claude
  Code verso applicazioni esterne o client automatizzati, autentica Claude Code con `ANTHROPIC_API_KEY`
  (oppure un provider cloud supportato come Amazon Bedrock, Google Cloud Vertex AI o Microsoft Foundry).
  L'utente è responsabile della conformità del proprio utilizzo ai termini di Anthropic.

### Disinstallazione

```bash
agents-api-bridge uninstall     # toglie gli hook dalla cartella dell'agente e il servizio
rm ~/.local/bin/claude-app-bridge ~/.local/bin/agents-api-bridge
rm -r ~/.local/state/claude-app-bridge
```

### Origine

Estratto dall'API locale di [agents-telegram-discord-bridge](https://github.com/andrea-barbato/agents-telegram-discord-bridge)
(un bridge Telegram verso sessioni Codex, Claude Code e agy), senza tutto ciò che serve solo a Telegram: niente
bot, niente gruppi, niente trascrizione vocale, niente inoltro delle richieste di permesso. Gli hook di Claude
Code si installano nella cartella dell'agente invece che globalmente; Codex e agy li avvia e li pilota il
servizio stesso (vedi [Agenti](#agenti)).

### Licenza

MIT, vedi [LICENSE](LICENSE). Copyright (c) 2026 Andrea Barbato ([@andrea-barbato](https://github.com/andrea-barbato)).
