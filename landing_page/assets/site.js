/* Page behaviour and Google Analytics 4.
 *
 * Analytics stays off until config.js has a Measurement ID AND the visitor
 * presses Allow. Nothing is sent to Google before that. */
(() => {
  const $ = (s, r = document) => r.querySelector(s);
  const $$ = (s, r = document) => [...r.querySelectorAll(s)];
  const GA = /^G-[A-Z0-9]+$/.test(window.RDPLINK_GA_ID || '') ? window.RDPLINK_GA_ID : '';
  const store = {
    get() { try { return localStorage.getItem('rdplink-analytics'); } catch { return null; } },
    set(v) { try { localStorage.setItem('rdplink-analytics', v); } catch { /* private mode */ } },
  };

  let on = false;
  const track = (name, params = {}) => { if (on) window.gtag('event', name, params); };
  function start() {
    if (on || !GA) return;
    window.dataLayer = window.dataLayer || [];
    window.gtag = function () { window.dataLayer.push(arguments); };
    window.gtag('consent', 'default', {
      analytics_storage: 'granted', ad_storage: 'denied',
      ad_user_data: 'denied', ad_personalization: 'denied',
    });
    window.gtag('js', new Date());
    window.gtag('config', GA, { allow_google_signals: false, allow_ad_personalization_signals: false });
    const s = document.createElement('script');
    s.async = true;
    s.src = 'https://www.googletagmanager.com/gtag/js?id=' + GA;
    document.head.append(s);
    on = true;
  }
  const banner = $('#consent');
  if (GA) {
    const choice = store.get();
    if (choice === 'yes') start();
    else if (choice !== 'no') banner.hidden = false;
    $('#gaYes').onclick = () => { store.set('yes'); banner.hidden = true; start(); };
    $('#gaNo').onclick = () => { store.set('no'); banner.hidden = true; };
    $('#gaReset').hidden = false;
    $('#gaReset').onclick = () => { banner.hidden = false; };
  }

  /* Links marked data-ev="name" report themselves; data-* become parameters. */
  document.addEventListener('click', (e) => {
    const el = e.target.closest('[data-ev]');
    if (!el) return;
    const { ev, ...rest } = el.dataset;
    track(ev, rest);
  });

  /* Tabs: buttons name the panel they show. */
  function tabs(list, onShow) {
    const buttons = $$('button', list);
    const show = (b) => {
      buttons.forEach((x) => {
        const sel = x === b;
        x.setAttribute('aria-selected', sel);
        x.tabIndex = sel ? 0 : -1;
        const p = document.getElementById(x.getAttribute('aria-controls'));
        if (p && p.classList.contains('swap')) p.hidden = !sel;
      });
      if (onShow) onShow(b);
    };
    buttons.forEach((b, i) => {
      b.addEventListener('click', () => show(b));
      b.addEventListener('keydown', (e) => {
        const step = { ArrowRight: 1, ArrowLeft: -1 }[e.key];
        if (!step) return;
        const next = buttons[(i + step + buttons.length) % buttons.length];
        next.focus(); show(next);
      });
    });
    return show;
  }

  const still = matchMedia('(prefers-reduced-motion: reduce)').matches;
  const play = (v) => { if (v && !still) v.play().catch(() => {}); };
  tabs($('#demoTabs'), (b) => {
    $$('#demo video').forEach((v) => v.pause());
    const v = $('#' + b.getAttribute('aria-controls') + ' video');
    v.currentTime = 0;
    v.play().catch(() => {});   // the visitor asked for it, so sound is fine
  });

  const wire = $('#wire');
  tabs($('#wireTabs'), (b) => {
    const lan = b.id === 'wLan';
    wire.dataset.m = lan ? 'lan' : 'wan';
    $('#wireText').textContent = lan
      ? 'On Wi-Fi, Ethernet or a cable straight between them, the two devices talk directly over an encrypted connection. The relay is not involved.'
      : 'Over the internet the shared device keeps an outgoing connection to your relay, so you never open a port on your router.';
  });

  const osShow = tabs($('#osTabs'));
  const ua = navigator.userAgent;
  const os = /Android/.test(ua) ? 'Android' : /Windows/.test(ua) ? 'Windows' : /Linux|X11/.test(ua) ? 'Linux' : 'Mac';
  osShow($('#tab' + os));

  /* The silent clip plays only while visible. Stories wait for the visitor. */
  const seen = new IntersectionObserver((all) => all.forEach((x) => {
    if (x.isIntersecting) play(x.target); else x.target.pause();
  }), { threshold: 0.35 });
  $$('video').forEach((v) => {
    if (v.muted) { if (still) v.controls = true; seen.observe(v); }
    v.addEventListener('play', () => track('demo_play', { clip: v.dataset.clip }), { once: true });
  });

  $$('[data-copy]').forEach((b) => b.addEventListener('click', async () => {
    const old = b.textContent;
    try { await navigator.clipboard.writeText(b.dataset.copy); b.textContent = 'Copied'; }
    catch { b.textContent = 'Press Ctrl+C'; }
    setTimeout(() => { b.textContent = old; }, 1600);
  }));
  $$('details').forEach((d) => d.addEventListener('toggle', () => {
    if (d.open) track('faq_open', { question: $('summary', d).textContent });
  }));
})();
