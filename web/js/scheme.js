// Applies the saved colour scheme before the page is drawn. A file of its own, loaded before the
// styles: the server's Content-Security-Policy runs no inline script.
try {
  const saved = localStorage.getItem('color-scheme');
  if (saved === 'light' || saved === 'dark') {
    document.querySelector('meta[name="color-scheme"]').content = saved;
  }
} catch (_) {}
