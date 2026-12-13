/* TinyNotify Service Worker：后台推送 + 点击跳转 */
self.addEventListener('install', e => self.skipWaiting());
self.addEventListener('activate', e => e.waitUntil(self.clients.claim()));

self.addEventListener('push', event => {
  let data = { title: '新通知', body: '', url: '/' };
  try {
    if (event.data) data = Object.assign(data, event.data.json());
  } catch (err) {
    data.body = event.data ? event.data.text() : '';
  }
  const options = {
    body: data.body || '',
    icon: '/icon.svg',
    badge: '/icon.svg',
    tag: 'tn-' + (data.id || Date.now()),
    renotify: true,
    data: { url: data.url || '/' },
    vibrate: data.priority >= 5 ? [80, 40, 80] : [40],
  };
  event.waitUntil(
    self.registration.showNotification(data.title || '新通知', options)
  );
});

self.addEventListener('notificationclick', event => {
  event.notification.close();
  const target = (event.notification.data && event.notification.data.url) || '/';
  event.waitUntil(
    self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then(list => {
      for (const c of list) {
        if ('focus' in c) {
          if ('navigate' in c && target.startsWith('/')) c.navigate(target);
          return c.focus();
        }
      }
      return self.clients.openWindow(target);
    })
  );
});