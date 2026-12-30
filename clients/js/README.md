# @burgrp/reg – JavaScript Client

JavaScript client library for the [reg](../../README.md) IoT registry.
Implements the same Provider/Consumer model as the Go client, with a
two-layer architecture and full batching support.

Requires **Node.js 18+** (uses native `fetch` and `node:test`).

## Installation

```bash
# From the clients/js directory
npm install
```

## Architecture

```
src/
  wire/
    consumer.js   – Low-level HTTP client for /consumer endpoint
    provider.js   – Low-level HTTP client for /provider endpoint
    index.js      – Wire layer exports
  client.js       – High-level Client with batching and TTL refresh
  index.js        – Main exports
test/
  wire/
    consumer.test.js
    provider.test.js
  client.test.js
```

### Wire Layer (`src/wire/`)

Thin wrappers around the REST API with no reactive behaviour:

| Class            | Methods                                    |
|------------------|--------------------------------------------|
| `ConsumerClient` | `getRegisters(names?, wait?)`, `requestChanges(changes)` |
| `ProviderClient` | `setRegisters(registers)`, `getChangeRequests(names, wait?)` |

Both constructors accept an optional custom `fetch` function for testing.

For related values, use a single `ProviderClient.setRegisters()` call.
Servers with atomic provider batches commit that PUT as a unit. Separate
`provide()` or `update()` calls are separate writes, not a transaction.

### High-Level Client (`src/client.js`)

Event-driven, with batching optimisation:

* Synchronous `consume()` calls share **one** initial snapshot and **one** long poll.
* Multiple `provide()` subscriptions share a **single** change-request poll.
* Providers automatically refresh their TTL at `ttl / 2` to prevent expiry.
* Change detection avoids redundant events when values are unchanged.

### Výpadek registry

Od verze `1.0.5` klient podporuje také odpovědi serveru `v1.0.11`, který
u nenastavených hodnot vynechává pole `value`. Tyto záznamy převádí na
`value: null`, nikoliv na normální stav; ostatní platné registry ve stejném
snímku zůstávají dostupné. Stejně zpracuje starší formát povelu `null`
v odpovědi `/provider`. Při odesílání se JavaScriptové `undefined`
zapíše jako explicitní JSON `null`; `false` ani `0` se nemění.

Pokud server při jmenovitém čtení vynechá požadovaný registr, `consume(name)`
oznámí `null` i při první potvrzené nedostupnosti. Před první odpovědí
hodnotu nevytváří. Metadata poslední známé hodnoty zůstávají při výpadku
zachovaná a opakovaná nedostupnost nevytváří další shodné události.
To pokrývá také novější servery, například `v1.0.15`, které chybějící
jména vynechávají. `consumeAll()` nadále rozlišuje existující nenastavený
registr (`value: null`) od odstraněného registru (`removed: true`).

Při chybě čtení `consume(name)` nastaví dotčenou hodnotu v cache na `null`
a oznámí ji událostí `value`. `consumeAll()` obdobně oznámí `null` pro
již známé registry, ale neoznačí je jako odstraněné. Metadata zůstávají
zachována. Opakovaná chyba nevytváří další shodné události.

Po úspěšném obnovení čtení klient oznámí skutečnou hodnotu, i když je
stejná jako před výpadkem. Opožděná chyba staršího požadavku nepřepíše
novější úspěšně načtená data; úmyslné ukončení odběru nevyvolá `null`.
Přechod nastává až při chybě požadavku, nikoliv samotným uplynutím doby
bez změny hodnoty. Automatické obnovování TTL poskytovatelů se nemění.

## Quick Start

```js
import { Client } from '@burgrp/reg'

const client = new Client('http://localhost:8080')
```

Or using the `REGISTRY` environment variable:

```js
import { createClientFromEnv } from '@burgrp/reg'

const client = createClientFromEnv()
```

## API

### `consume(name)` → `ConsumerSubscription`

Subscribe to a register. The client collects active names in a microtask,
then starts a no-wait GET and a long poll for the same set of names.
Adding a subscription restarts these reads for the full set. Late responses
from the previous set are ignored. A newer poll result also supersedes a
delayed initial response.

Each snapshot still emits individual `value` events synchronously. Subscribe
to related fields together and defer combined calculations to a microtask
so that all changes from that snapshot have been delivered. Polling observes
current state, not necessarily every intermediate update.

```js
const sub = client.consume('temperature')

sub.on('value', ({ value, metadata }) => {
  console.log('temperature:', value, metadata)
})

// Request a value change from the provider
await sub.request(22.0)

// Stop receiving updates
sub.stop()
```

**Events:**
* `'value'` – `{ value, metadata }` – emitted on initial fetch and each change

---

### `consumeAll()` → `ConsumeAllSubscription`

Subscribe to all registers. Emits one `'update'` event per register on
initial fetch, then emits for each changed register on every poll.

```js
const sub = client.consumeAll()

sub.on('update', ({ name, value, metadata, removed }) => {
  if (removed) {
    console.log(name, 'expired')
    return
  }
  console.log(name, '=', value)
})

// Request a value change for a specific register by name
await sub.request('temperature', 22.0)

sub.stop()
```

**Events:**
* `'update'` – `{ name, value, metadata }` for a changed register
* `'update'` – `{ name, removed: true }` when a register expires

**Methods:**
* `request(name, value)` – return a Promise that sends a change request to the provider

---

### `provide(name, value, metadata?, ttl?)` → `ProviderSubscription`

Publish a register and keep it alive. Sets the register immediately, then
continuously refreshes the TTL so it does not expire while the provider is
running. Only one active provider per register is allowed on a client instance.

```js
const pub = client.provide(
  'temperature',
  21.5,
  { unit: 'celsius', location: 'living-room' },
  '5s'       // TTL – default "5s"
)

// React to consumer change requests
pub.on('change', async requestedValue => {
  // validate / accept / modify, then update
  await pub.update(requestedValue)
})

// Push a new value at any time
await pub.update(22.0)

// Stop providing (register will expire after TTL)
pub.stop()
```

**Events:**
* `'change'` – `value` – emitted when a consumer requests a value change

---

## Constructor Options

```js
const client = new Client('http://localhost:8080', {
  fetch: customFetchFn,          // default: globalThis.fetch
  consumerPollInterval: 5000,    // ms, default: 5000
  providerPollInterval: 30000,   // ms, default: 30000
})
```

## REST API Contract

| Method | Endpoint    | Description                                  |
|--------|-------------|----------------------------------------------|
| GET    | `/consumer` | Read registers; `?name=X&name=Y&wait=5s`     |
| PUT    | `/consumer` | Request value changes (202 Accepted)         |
| PUT    | `/provider` | Set registers with value, metadata, TTL      |
| GET    | `/provider` | Poll for consumer change requests; `?name=X&wait=30s` |

**Request / Response format (provider PUT):**
```json
{
  "registers": {
    "temperature": {
      "value": 21.5,
      "metadata": { "unit": "celsius" },
      "ttl": "5s"
    }
  }
}
```

## Running Tests

```bash
npm test
```

Tests use the Node.js built-in `node:test` runner – no extra dependencies
needed. The fetch function is injected via constructor, so no real server
is required.
