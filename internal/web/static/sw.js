// Vitals service worker: shows the alert notifications the agent pushes
// (Web Push) and opens the alert when one is tapped. It caches nothing.

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));

self.addEventListener('push', e => {
  let m = {};
  if (e.data) {
    try { m = e.data.json(); } catch (err) { m = { body: e.data.text() }; }
  }
  e.waitUntil(self.registration.showNotification(m.title || 'Vitals', {
    body: m.body || '',
    tag: m.tag || undefined,
    renotify: !!m.tag,
    icon: 'icon-192.png',
    badge: 'badge-96.png',
    timestamp: m.when ? m.when * 1000 : Date.now(),
    requireInteraction: m.status === 'CRITICAL',
    data: { url: m.url || './' },
  }));
});

self.addEventListener('notificationclick', e => {
  e.notification.close();
  const url = new URL((e.notification.data && e.notification.data.url) || './', self.registration.scope).href;
  e.waitUntil((async () => {
    const wins = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
    for (const w of wins) {
      if (w.url.startsWith(self.registration.scope)) {
        w.postMessage({ type: 'open', url });
        return w.focus();
      }
    }
    return self.clients.openWindow(url);
  })());
});

// The browser renewed the subscription: tell the agent, keeping the
// device's settings.
self.addEventListener('pushsubscriptionchange', e => {
  e.waitUntil((async () => {
    const old = e.oldSubscription;
    let sub = e.newSubscription;
    if (!sub && old && old.options && old.options.applicationServerKey) {
      sub = await self.registration.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: old.options.applicationServerKey });
    }
    if (!sub) return;
    await fetch(new URL('api/v1/push/devices', self.registration.scope), {
      method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ...sub.toJSON(), replaces: old ? old.endpoint : '' }),
    });
  })());
});
