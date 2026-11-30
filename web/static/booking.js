(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);
  const eventID = $('booking-app').dataset.eventId;
  const storageKey = `seat-booking:pending:${eventID}`;
  const messages = {
    seat_unavailable: 'Место уже занято',
    hold_expired: 'Время бронирования истекло',
    session_required: 'Сессия завершилась. Обновите страницу.',
    idempotency_key_reused: 'Эта попытка уже использована для другого кресла.',
    not_found: 'Мероприятие, место или бронь не найдены.',
    invalid_request: 'Не удалось отправить запрос. Обновите страницу.',
    temporarily_unavailable: 'Сервис временно недоступен. Повторите попытку.',
    network_error: 'Ответ не получен. Повторите попытку — ваша операция сохранена.',
  };

  let seats = [];
  let loaded = false;
  let busy = false;
  let online = false;
  let selectedHold = null;
  let pending = readPending();
  let pendingConfirmation = null;
  let retryAction = null;
  let readVersion = 0;
  let refreshing = false;
  let refreshAgain = false;
  let clock = { server: Date.now(), received: performance.now(), started: -Infinity };
  let expiredNoticeFor = null;
  let currentHold = null;
  let lastRefresh = 0;

  class APIError extends Error {
    constructor(code, status) {
      super(code);
      this.code = code;
      this.status = status;
    }
  }

  function readPending() {
    try {
      const item = JSON.parse(sessionStorage.getItem(storageKey));
      if (item && typeof item.key === 'string' && Number.isSafeInteger(item.seatID) && item.seatID > 0) return item;
    } catch (_) { /* Storage may be unavailable in a restricted browser. */ }
    return null;
  }

  function savePending(value) {
    pending = value;
    try {
      if (value) sessionStorage.setItem(storageKey, JSON.stringify(value));
      else sessionStorage.removeItem(storageKey);
    } catch (_) { /* In-memory retries still retain the key. */ }
  }

  function operationKey() {
    if (crypto.randomUUID) return crypto.randomUUID();
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    bytes[6] = (bytes[6] & 15) | 64;
    bytes[8] = (bytes[8] & 63) | 128;
    const hex = [...bytes].map((b) => b.toString(16).padStart(2, '0')).join('');
    return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
  }

  async function api(path, options = {}) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 12000);
    const started = performance.now();
    try {
      const response = await fetch(path, { credentials: 'same-origin', cache: 'no-store', ...options, signal: controller.signal });
      const data = response.status === 204 ? null : await response.json();
      if (!response.ok) {
        throw new APIError(data?.error?.code || 'temporarily_unavailable', response.status);
      }
      if (data?.server_time && started >= clock.started) {
        // Anchor to the server's clock, not the spectator's wall clock. Half the
        // round trip approximates transit time; the server decides the deadline.
        const received = performance.now();
        clock = { server: Date.parse(data.server_time) + (received - started) / 2, received, started };
      }
      return data;
    } catch (error) {
      // AbortError is a DOMException with a numeric, read-only .code (20).
      // Treat every transport/decoding failure as uncertain, including timeout,
      // rather than dropping an idempotency key after a possibly committed POST.
      if (error instanceof APIError) throw error;
      throw new APIError('network_error');
    } finally {
      clearTimeout(timeout);
    }
  }

  function serverNow() {
    return clock.server + performance.now() - clock.received;
  }

  function notify(message, retry = null, success = false) {
    $('notice-text').textContent = message;
    $('notice').hidden = !message;
    $('notice').classList.toggle('success', success);
    $('retry-button').hidden = !retry;
    retryAction = retry;
  }

  function report(error, retry) {
    const recoverable = error.code === 'network_error' || error.code === 'temporarily_unavailable';
    notify(messages[error.code] || 'Не удалось выполнить запрос. Попробуйте ещё раз.', recoverable ? retry : null);
  }

  function showExpiryNotice() {
    // An uncertain POST may already have committed. Expiry must not hide the
    // only retry control and leave a saved create intent blocking all seats.
    if (pendingConfirmation) {
      const holdID = pendingConfirmation.holdID;
      notify('Срок брони прошёл, но ответ на подтверждение не получен. Проверьте билет повтором.',
        () => confirmHold(holdID));
    } else notify(messages.hold_expired, pending ? submitPending : null);
  }

  function setConnection(value) {
    online = value;
    $('connection-status').classList.toggle('offline', !value);
    $('connection-status').replaceChildren();
    const dot = document.createElement('i');
    dot.className = 'live-dot';
    dot.setAttribute('aria-hidden', 'true');
    $('connection-status').append(dot, document.createTextNode(value ? 'Схема актуальна' : 'Нет связи с сервером'));
  }

  function labelFor(seat) {
    if (seat.mine && seat.status === 'held') return 'Ваша бронь';
    if (seat.mine && seat.status === 'confirmed') return 'Ваш билет';
    return seat.status === 'available' ? 'Свободно' : 'Занято';
  }

  function renderSeats() {
    const activeSeat = document.activeElement?.dataset?.seatId;
    const map = $('seat-map');
    map.replaceChildren();
    const rows = new Map();
    for (const seat of seats) {
      const rowLabel = seat.label.replace(/\d+$/, '') || '•';
      if (!rows.has(rowLabel)) rows.set(rowLabel, []);
      rows.get(rowLabel).push(seat);
    }
    for (const [label, rowSeats] of rows) {
      const row = document.createElement('div');
      row.className = 'seat-row';
      row.setAttribute('role', 'group');
      row.setAttribute('aria-label', `Ряд ${label}`);
      const rowMarker = document.createElement('span');
      rowMarker.className = 'row-label';
      rowMarker.textContent = label;
      rowMarker.setAttribute('aria-hidden', 'true');
      row.append(rowMarker);
      for (const seat of rowSeats) {
        const button = document.createElement('button');
        button.type = 'button';
        button.className = `seat ${seat.status}${seat.mine ? ' mine' : ''}${pending?.seatID === seat.seat_id ? ' pending' : ''}`;
        button.dataset.seatId = seat.seat_id;
        button.disabled = busy || Boolean(pending) || (seat.status !== 'available' && !seat.mine);
        button.setAttribute('aria-label', `${seat.label} — ${labelFor(seat)}`);
        if (seat.mine) button.setAttribute('aria-pressed', 'true');
        const number = document.createElement('span');
        number.className = 'seat-number';
        number.textContent = seat.label;
        const caption = document.createElement('span');
        caption.className = 'seat-caption';
        caption.textContent = labelFor(seat);
        button.append(number, caption);
        button.addEventListener('click', () => {
          if (seat.mine) {
            selectedHold = seat.hold_id || seat.ticket_id;
            renderPanel();
          } else createChoice(seat.seat_id);
        });
        row.append(button);
      }
      row.append(rowMarker.cloneNode(true));
      map.append(row);
    }
    if (!seats.length) {
      const empty = document.createElement('p');
      empty.className = 'loading-copy';
      empty.textContent = 'В этом зале пока нет кресел.';
      map.append(empty);
    }
    map.setAttribute('aria-busy', 'false');
    const available = seats.filter((s) => s.status === 'available').length;
    $('availability').textContent = available ? `Свободно ${available} из ${seats.length}` : 'Свободных мест нет';
    $('availability').classList.toggle('full', !available);
    if (activeSeat) map.querySelector(`[data-seat-id="${Number(activeSeat)}"]`)?.focus({ preventScroll: true });
  }

  function ownSeat() {
    const mine = seats.filter((s) => s.mine);
    return mine.find((s) => s.hold_id === selectedHold || s.ticket_id === selectedHold)
      || mine.find((s) => s.status === 'held') || mine[0];
  }

  function renderPanel() {
    const seat = ownSeat();
    currentHold = seat?.status === 'held' ? seat : null;
    $('empty-panel').hidden = Boolean(seat);
    $('hold-panel').hidden = !currentHold;
    $('ticket-panel').hidden = seat?.status !== 'confirmed';
    if (currentHold) {
      $('hold-seat').textContent = currentHold.label;
      updateCountdown();
    } else if (seat?.status === 'confirmed') {
      $('ticket-seat').textContent = seat.label;
      $('ticket-id').textContent = seat.ticket_id;
    }
  }

  function render() {
    if (loaded) renderSeats();
    renderPanel();
    $('refresh-button').disabled = busy;
    $('retry-button').disabled = busy;
  }

  function updateCountdown() {
    if (!currentHold) return;
    const remaining = Math.max(0, Date.parse(currentHold.expires_at) - serverNow());
    const seconds = Math.ceil(remaining / 1000);
    $('countdown').textContent = `${String(Math.floor(seconds / 60)).padStart(2, '0')}:${String(seconds % 60).padStart(2, '0')}`;
    $('countdown').classList.toggle('ending', seconds <= 30);
    $('confirm-button').disabled = busy || Boolean(pending) || remaining <= 0;
    if (remaining <= 0 && expiredNoticeFor !== currentHold.hold_id && !busy) {
      expiredNoticeFor = currentHold.hold_id;
      showExpiryNotice();
      // Availability comes from this fresh snapshot, never from a client-only
      // change to a seat's status.
      void refresh();
    }
  }

  async function refresh({ quiet = false } = {}) {
    if (busy) return;
    if (refreshing) {
      refreshAgain = true;
      return;
    }
    refreshing = true;
    const version = ++readVersion;
    const previousHold = currentHold;
    try {
      const event = await api(`/api/events/${eventID}/seats`);
      if (version !== readVersion) return;
      seats = event.seats;
      loaded = true;
      lastRefresh = performance.now();
      setConnection(true);
      if (pendingConfirmation && seats.some((s) => s.mine && s.status === 'confirmed' && s.seat_id === pendingConfirmation.seatID)) {
        pendingConfirmation = null;
        notify('Готово! Ваш билет оформлен.', null, true);
      }
      if (event.title) {
        document.title = `${event.title} · seat-booking`;
        $('hall-title').textContent = event.title;
      }
      const previousStillOwned = previousHold && seats.some((s) => s.mine && s.seat_id === previousHold.seat_id);
      if (previousHold && !previousStillOwned && Date.parse(previousHold.expires_at) <= serverNow()) {
        expiredNoticeFor = previousHold.hold_id;
        showExpiryNotice();
      }
      render();
    } catch (error) {
      if (version !== readVersion) return;
      setConnection(false);
      if (!quiet || !loaded) report(error, () => refresh());
    } finally {
      refreshing = false;
      // A mutation can finish while an older read is still in flight. Its
      // invalidated response must be followed by a fresh post-mutation read.
      if (refreshAgain) {
        refreshAgain = false;
        void refresh({ quiet });
      }
    }
  }

  async function createChoice(seatID) {
    if (busy || pending) return;
    pendingConfirmation = null;
    savePending({ key: operationKey(), seatID });
    await submitPending();
  }

  async function submitPending() {
    if (busy || !pending) return;
    const operation = pending;
    busy = true;
    ++readVersion;
    notify('Бронируем ваше место…');
    render();
    try {
      const hold = await api('/api/holds', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Idempotency-Key': operation.key },
        body: JSON.stringify({ seat_id: operation.seatID }),
      });
      savePending(null);
      selectedHold = hold.hold_id;
      expiredNoticeFor = null;
      if (hold.status === 'held') {
        const seat = seats.find((s) => s.seat_id === hold.seat_id);
        if (seat) Object.assign(seat, { status: 'held', mine: true, hold_id: hold.hold_id, expires_at: hold.expires_at });
        notify('Место за вами. Осталось подтвердить участие.', null, true);
      } else if (hold.status === 'expired') {
        notify(messages.hold_expired);
      } else notify('Ваш билет уже оформлен.', null, true);
      setConnection(true);
    } catch (error) {
      // Only definitive errors release an intent. A timeout, disconnect or 503
      // can happen after COMMIT: retries must retain the original operation key.
      if (error.code !== 'network_error' && error.code !== 'temporarily_unavailable') savePending(null);
      report(error, submitPending);
      if (pending) setConnection(false);
    } finally {
      busy = false;
      render();
      await refresh({ quiet: true });
      // A snapshot may recover the hold while the original reply is unknown.
      // Keep a visible way to resolve the saved operation before a new choice.
      if (pending) notify('Ответ на бронирование не получен. Повторите ту же попытку.', submitPending);
    }
  }

  async function confirmHold(holdID) {
    if (busy || !holdID) return;
    busy = true;
    pendingConfirmation = { holdID, seatID: seats.find((s) => s.hold_id === holdID)?.seat_id };
    ++readVersion;
    notify('Оформляем билет…');
    render();
    try {
      const ticket = await api(`/api/holds/${holdID}/confirm`, { method: 'POST' });
      pendingConfirmation = null;
      const seat = seats.find((s) => s.seat_id === ticket.seat_id);
      if (seat) {
        Object.assign(seat, { status: 'confirmed', mine: true, ticket_id: ticket.ticket_id });
        delete seat.hold_id;
        delete seat.expires_at;
      }
      selectedHold = ticket.ticket_id;
      notify('Готово! Ваш билет оформлен.', null, true);
      setConnection(true);
    } catch (error) {
      if (error.code !== 'network_error' && error.code !== 'temporarily_unavailable') pendingConfirmation = null;
      report(error, () => confirmHold(holdID));
      if (error.code === 'network_error' || error.code === 'temporarily_unavailable') setConnection(false);
    } finally {
      busy = false;
      render();
      await refresh({ quiet: true });
    }
  }

  async function start() {
    if (busy) return;
    busy = true;
    try {
      // Two fresh tabs can otherwise both POST without a cookie, create two
      // spectators and overwrite each other's Set-Cookie. The origin-wide
      // lock makes the next tab send the cookie established by the first one.
      // Web Locks is available in modern browsers on localhost and HTTPS.
      const initialize = () => api('/api/demo/session', { method: 'POST' });
      if (navigator.locks) await navigator.locks.request('seat-booking:demo-session', initialize);
      else await initialize();
      notify('');
    } catch (error) {
      setConnection(false);
      report(error, start);
      busy = false;
      render();
      return;
    }
    busy = false;
    await refresh();
    if (pending) await submitPending();
  }

  $('confirm-button').addEventListener('click', () => { void confirmHold(currentHold?.hold_id); });
  $('retry-button').addEventListener('click', () => { if (retryAction && !busy) void retryAction(); });
  $('refresh-button').addEventListener('click', () => { void refresh(); });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') { updateCountdown(); void refresh({ quiet: true }); }
  });
  window.addEventListener('focus', () => { if (performance.now() - lastRefresh > 750) void refresh({ quiet: true }); });
  window.addEventListener('online', () => { void refresh({ quiet: true }); });
  setInterval(updateCountdown, 250);
  setInterval(() => {
    if (document.visibilityState === 'visible' && !busy) void refresh({ quiet: online });
  }, 15000);
  void start();
})();
