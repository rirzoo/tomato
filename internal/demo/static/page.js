"use strict";

// The demo page. One visitor plays everyone in an order: customer, payment
// provider, restaurant and three riders. Each has their own login token, and
// everything goes through the public API.

// The contest publishes this test secret, so it isn't a real secret. A real
// payment provider would sign on its own server, never in a browser.
const PAYMENT_TEST_SECRET = "whsec_aiopen_r2_test";
const OFFER_SECONDS = 30;
const RIDE_SECONDS = 12; // a ride on this page; a real one takes minutes

// Each visit starts somewhere else, so that two visitors don't get each
// other's riders. Dispatch looks at most 10 km around a restaurant. These are
// inland cities, chosen so that a home rarely lands in a lake.
const CITIES = [
  [28.61, 77.21], [28.45, 77.05], [18.53, 73.86], [23.03, 72.57], [26.90, 75.79], [26.85, 80.95],
  [21.14, 79.08], [22.72, 75.86], [30.70, 76.71], [11.02, 76.97], [30.90, 75.85], [21.24, 81.63],
];
const near = CITIES[Math.floor(Math.random() * CITIES.length)].map((x) => x + (Math.random() - 0.5) * 0.12);

const STEPS = ["Paid", "Cooking", "Ready", "On the way", "Delivered"];
const $ = (id) => document.getElementById(id);
const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const rupees = (n) => "₹" + n.toLocaleString("en-IN");

let s; // everything about the current order
function reset() {
  s = { people: null, order: null, live: null, paid: false, rider: null, offer: null, ignored: null, arrived: "", over: false };
}

// ---- API ----

async function api(method, path, token, body, headers = {}) {
  const reply = await fetch(path, {
    method,
    headers: { "Content-Type": "application/json", ...(token && { Authorization: "Bearer " + token }), ...headers },
    body: typeof body === "string" ? body : body && JSON.stringify(body),
  });
  const data = await reply.json().catch(() => null);
  if (!reply.ok) throw new Error(data?.error?.message || "The server didn't answer. Please try again.");
  return data;
}

async function pay() {
  const body = JSON.stringify({
    id: "evt_" + crypto.randomUUID(), type: "payment.succeeded",
    data: { order_id: s.order.id, amount: s.order.total },
  });
  const time = Math.floor(Date.now() / 1000);
  const text = new TextEncoder();
  const key = await crypto.subtle.importKey("raw", text.encode(PAYMENT_TEST_SECRET), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", key, text.encode(time + "." + body)));
  const hex = [...mac].map((b) => b.toString(16).padStart(2, "0")).join("");
  await api("POST", "/api/payments/webhook", null, body, { "X-Signature": `t=${time},v1=${hex}` });
}

const setStatus = (who, status) => api("POST", `/api/orders/${s.order.id}/status`, who.token, { status });
const ping = (rider) => api("POST", `/api/riders/${rider.id}/location`, rider.token, rider.at);

// ---- Live tracking ----

// follow reads the order's live stream until the order ends. The browser's own
// EventSource can't send a login token, so this reads the stream by hand. After
// a break it sends the last id it saw, and the server first sends what we missed.
async function follow(run) {
  let last = "", wait = 1000;
  while (run === s && !run.over) {
    try {
      const reply = await fetch(`/api/orders/${run.order.id}/track`, {
        headers: { Authorization: "Bearer " + run.people.customer.token, ...(last && { "Last-Event-ID": last }) },
      });
      if (!reply.ok) throw new Error("tracking: " + reply.status);
      const reader = reply.body.pipeThrough(new TextDecoderStream()).getReader();
      let text = "";
      for (;;) {
        const { value, done } = await reader.read();
        if (done || run !== s) break;
        text += value;
        const messages = text.split("\n\n");
        text = messages.pop(); // the last one may not be complete yet
        for (const message of messages) {
          for (const line of message.split("\n")) {
            if (line.startsWith("id:")) last = line.slice(3).trim();
            if (line.startsWith("retry:")) wait = Number(line.slice(6)) || wait;
            if (line.startsWith("data:")) onUpdate(JSON.parse(line.slice(5)));
          }
        }
      }
      reader.cancel().catch(() => {});
    } catch (error) {
      console.warn(error);
    }
    if (run === s && !run.over) await sleep(wait);
  }
}

function onUpdate(update) {
  const before = s.live;
  s.live = update;
  if (before?.status !== update.status) {
    const text = {
      ACCEPTED: "The restaurant accepted the order.",
      READY: "The food is ready. Dispatch looks for the nearest rider.",
      PICKED_UP: "The rider picked up the food.",
      DELIVERED: "Delivered. The rider is free for the next order.",
      CANCELLED: "The order was cancelled.",
    }[update.status];
    if (text) log(text);
  }
  if (!before?.promised_at && update.promised_at) {
    s.paid = true;
    log("The payment's signature is valid. The promised time is saved, and the restaurant can see the order.");
  }
  s.over = update.status === "DELIVERED" || update.status === "CANCELLED";
  if (update.rider) moveRider(update.rider);
  render();
}

// ---- Riders ----

// Riders report their position and look for offers, as the app on a real
// rider's phone would.
async function runRiders(run) {
  for (let tick = 0; run === s && !run.over; tick++) {
    if (tick % 10 === 0) run.people.riders.forEach((r) => ping(r).catch(console.warn));
    if (run.live?.status === "READY" && !run.rider) await lookForOffers(run).catch(console.warn);
    render();
    await sleep(1000);
  }
}

async function lookForOffers(run) {
  const lists = await Promise.all(run.people.riders.map((r) => api("GET", `/api/riders/${r.id}/offers`, r.token)));
  if (run !== s || run.rider) return;
  let current = null;
  lists.forEach(({ offers }, i) => {
    const offer = offers.find((o) => o.order_id === run.order.id);
    if (offer) current = { id: offer.offer_id, rider: run.people.riders[i] };
  });
  if (current?.id === run.offer?.id) return;
  if (run.offer) log(`${run.offer.rider.name}'s offer ran out.`);
  if (current) {
    current.until = Date.now() + OFFER_SECONDS * 1000;
    log(`Offered to ${current.rider.name}, who has ${OFFER_SECONDS} seconds.`);
  }
  run.offer = current;
}

// ride moves the rider in a straight line, sending a position every second.
async function ride(run, rider, to, place) {
  const from = rider.at;
  for (let i = 1; i <= RIDE_SECONDS && run === s && !run.over; i++) {
    await sleep(1000);
    const share = i / RIDE_SECONDS;
    rider.at = { lat: from.lat + (to.lat - from.lat) * share, lng: from.lng + (to.lng - from.lng) * share };
    await ping(rider).catch(console.warn);
  }
  run.arrived = place;
  if (run === s) render();
}

// ---- Map ----

const map = L.map("map", { zoomControl: false }).setView(near, 14);
L.control.zoom({ position: "bottomleft" }).addTo(map);
L.tileLayer("https://tile.openstreetmap.org/{z}/{x}/{y}.png", {
  maxZoom: 19,
  referrerPolicy: "origin", // OpenStreetMap wants to know which site is asking
  attribution: '&copy; <a href="https://www.openstreetmap.org/copyright">OpenStreetMap</a> contributors',
}).addTo(map);
const pins = L.layerGroup().addTo(map);

function pin(at, name, kind) {
  const label = document.createElement("span");
  label.textContent = name;
  return L.marker(at, { icon: L.divIcon({ className: "pin " + kind, html: label }), keyboard: false, interactive: false }).addTo(pins);
}

function drawMap() {
  pins.clearLayers();
  const { riders } = s.people;
  pin(s.order.pickup, "Restaurant", "");
  pin(s.order.dropoff, "Home", "");
  for (const r of riders) r.pin = pin(r.at, r.name, "idle");
  const narrow = innerWidth <= 860;
  map.fitBounds([s.order.pickup, s.order.dropoff, ...riders.map((r) => r.at)].map((p) => [p.lat, p.lng]), { padding: narrow ? [36, 36] : [90, 90] });
}

// moveRider shows the position the customer was sent, not the one we know here.
function moveRider({ id, lat, lng }) {
  const rider = s.people.riders.find((r) => r.id === id);
  if (!rider?.pin) return;
  rider.pin.getElement()?.classList.replace("idle", "active");
  rider.pin.setLatLng([lat, lng]);
}

// ---- Screen ----

function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}

function log(text) {
  $("log").append(el("li", {}, el("time", {}, new Date().toLocaleTimeString("en-GB")), el("span", {}, text)));
}

// button runs its action once at a time and shows what went wrong, if anything.
function button(text, action, quiet) {
  const b = el("button", { type: "button", className: quiet ? "quiet" : "" }, text);
  b.onclick = async () => {
    const buttons = [...$("action").querySelectorAll("button")];
    $("action").querySelector(".error")?.remove();
    buttons.forEach((x) => (x.disabled = true));
    try {
      await action();
    } catch (error) {
      $("action").append(el("p", { className: "error", role: "alert" }, error.message));
    }
    buttons.forEach((x) => (x.disabled = false));
    render();
  };
  return b;
}

// headline is what the customer reads: a title and one line below it.
function headline() {
  const { live } = s;
  if (!s.order) return s.people ? ["What would you like?", "The server sets the prices."] : null;
  if (!s.paid) return live?.status === "CANCELLED" ? ["Order cancelled", "Nothing was charged."] : ["Waiting for payment", "The restaurant can't see the order yet."];
  if (live.status === "DELIVERED") return ["Delivered", live.late ? "It came later than promised." : "It came within the promised time."];
  if (live.status === "CANCELLED") return ["Order cancelled", "Operations was asked to refund it."];
  const minutes = live.eta_minutes;
  const title = minutes > 0 ? `Arriving in ${minutes} min` : "Arriving now";
  const text = {
    PLACED: "Waiting for the restaurant to accept.",
    ACCEPTED: "The kitchen is cooking.",
    READY: live.rider ? "A rider is on the way to the restaurant." : "The food is ready. Finding a rider.",
    PICKED_UP: "Your food is on the way.",
  }[live.status];
  return [title, live.late ? text + " It's running late." : text];
}

// action says who acts next. The first item names the screen, so that it is
// only rebuilt when it changes, and a button never disappears under a click.
function action() {
  const { live, people, offer, rider } = s;
  if (!people) return ["start", "", "", [button("Start an order", start)]];
  if (!s.order) return ["menu"]; // start() draws the menu
  if (s.over) return ["over", "", "", [button("Start another", restart)]];
  if (!s.paid) return ["pay", "Payment", "A pretend payment, signed with the contest's published test key.", [
    button("Pay " + rupees(s.order.total), pay),
    button("Cancel order", () => setStatus(people.customer, "CANCELLED"), true)]];
  if (live.status === "PLACED") return ["accept", "Restaurant", "A new, paid order came in.", [button("Accept order", () => setStatus(people.restaurant, "ACCEPTED"))]];
  if (live.status === "ACCEPTED") return ["ready", "Restaurant", "Press this when the food is packed.", [button("Food is ready", () => setStatus(people.restaurant, "READY"))]];
  if (live.status === "READY" && !rider) {
    if (!offer) return ["search", "Dispatch", "Looking for the nearest rider with room.", []];
    if (s.ignored === offer.id) return ["ignored" + offer.id, offer.rider.name, "Not answering. When the time is up, the offer moves on.", [], true];
    return ["offer" + offer.id, offer.rider.name, "New delivery offer. Seconds left to accept:", [
      button("Accept", () => accept(offer)),
      button("Ignore", async () => { s.ignored = offer.id; log(offer.rider.name + " ignores the offer."); }, true)], true];
  }
  if (live.status === "READY") {
    return s.arrived === "restaurant"
      ? ["pickup", rider.name, "At the restaurant.", [button("Pick up food", pickUp)]]
      : ["toShop", rider.name, "Riding to the restaurant, faster than in real life.", []];
  }
  return s.arrived === "home"
    ? ["deliver", rider.name, "At the customer's door.", [button("Hand over food", () => setStatus(rider, "DELIVERED"))]]
    : ["toHome", rider.name, "Riding to the customer, faster than in real life.", []];
}

let shown = "";
function render() {
  const top = headline();
  if (top) {
    if ($("headline").textContent !== top[0]) $("headline").textContent = top[0];
    if ($("detail").textContent !== top[1]) $("detail").textContent = top[1];
  }
  $("steps").hidden = $("support").hidden = $("history").hidden = !s.order;
  if (s.order) {
    const at = !s.paid ? -1 : { PLACED: 0, ACCEPTED: 1, READY: 2, PICKED_UP: 3, DELIVERED: 4, CANCELLED: -1 }[s.live.status];
    $("steps").replaceChildren(...STEPS.map((name, i) => {
      const step = el("li", { className: i < at ? "done" : i === at ? "now" : "" }, name);
      if (i === at) step.setAttribute("aria-current", "step");
      return step;
    }));
  }
  const [key, who, text, buttons, countdown] = action();
  if (key !== shown && key !== "menu") {
    const parts = [];
    if (who) parts.push(el("h2", {}, who));
    if (text) parts.push(el("p", {}, text));
    if (countdown) parts.push(el("div", { className: "left", id: "left" }));
    if (buttons.length) parts.push(el("div", { className: "row" }, ...buttons));
    $("action").replaceChildren(...parts);
  }
  shown = key;
  if (countdown && $("left")) $("left").textContent = Math.max(0, Math.ceil((s.offer.until - Date.now()) / 1000));
}

// ---- What the buttons do ----

async function start() {
  const made = await api("POST", "/api/eval/actors", null, {
    riders: 3, restaurants: 1, customers: 1, rider_capacity: 5, near: { lat: near[0], lng: near[1] },
  });
  const customer = made.customers[0], restaurant = made.restaurants[0];
  const { items } = await api("GET", `/api/restaurants/${restaurant.id}/menu`, customer.token);
  s.people = { customer, restaurant, riders: made.riders.map((r, i) => ({ ...r, name: "Rider " + (i + 1) })) };

  const chosen = Object.fromEntries(items.map((item, i) => [item.id, i === 0 ? 1 : 0]));
  const key = crypto.randomUUID(); // pressing twice still makes only one order
  const place = button("Place order", () => placeOrder(chosen, key));
  const total = () => {
    const sum = items.reduce((t, item) => t + item.price * chosen[item.id], 0);
    place.textContent = sum ? "Order for " + rupees(sum) : "Choose a dish";
    place.disabled = !sum;
  };
  const rows = items.map((item) => {
    const count = el("span", { ariaLive: "polite" }, String(chosen[item.id]));
    const change = (by, sign, word) => {
      const b = el("button", { type: "button", className: "quiet", ariaLabel: `${word} ${item.name}` }, sign);
      b.onclick = () => {
        chosen[item.id] = Math.min(9, Math.max(0, chosen[item.id] + by));
        count.textContent = chosen[item.id];
        total();
      };
      return b;
    };
    return el("div", { className: "dish" }, el("span", {}, item.name), el("span", {}, rupees(item.price)),
      el("div", { className: "count" }, change(-1, "-", "Remove one"), count, change(1, "+", "Add one")));
  });
  $("action").replaceChildren(...rows, el("div", { className: "row" }, place));
  total();
}

async function placeOrder(chosen, key) {
  const { customer, restaurant, riders } = s.people;
  const items = Object.entries(chosen).filter(([, n]) => n).map(([item_id, quantity]) => ({ item_id, quantity }));
  s.order = await api("POST", "/api/orders", customer.token, { restaurant_id: restaurant.id, items }, { "Idempotency-Key": key });
  s.live = { status: "PLACED" };
  $("log").replaceChildren();
  log("Order saved. The restaurant can't see it until it's paid.");
  // Put the riders 0.4, 0.9 and 1.4 km from the restaurant, in different directions.
  const turn = Math.random() * 2 * Math.PI;
  riders.forEach((r, i) => {
    const km = 0.4 + i * 0.5, angle = turn + (i * 2 * Math.PI) / 3, { lat, lng } = s.order.pickup;
    r.at = { lat: lat + (km * Math.sin(angle)) / 111, lng: lng + (km * Math.cos(angle)) / (111 * Math.cos((lat * Math.PI) / 180)) };
  });
  drawMap();
  follow(s);
  runRiders(s);
}

async function accept(offer) {
  await api("POST", `/api/riders/${offer.rider.id}/offers/${offer.id}/accept`, offer.rider.token);
  s.rider = offer.rider;
  s.offer = null;
  log(offer.rider.name + " accepted. No other rider can get this order now.");
  ride(s, s.rider, s.order.pickup, "restaurant");
}

async function pickUp() {
  await setStatus(s.rider, "PICKED_UP");
  ride(s, s.rider, s.order.dropoff, "home");
}

function restart() {
  reset();
  pins.clearLayers();
  $("answer").textContent = "";
  return start();
}

$("ask").onsubmit = async (event) => {
  event.preventDefault();
  const send = event.target.querySelector("button"), run = s;
  send.disabled = true;
  $("answer").textContent = "Looking it up. This can take a few seconds.";
  let text;
  try {
    const reply = await api("POST", "/api/support/ask", run.people.customer.token, { question: $("question").value, order_id: run.order.id });
    text = reply.answer;
  } catch (error) {
    text = error.message;
  }
  if (run === s) $("answer").textContent = text;
  send.disabled = false;
};

reset();
render();
