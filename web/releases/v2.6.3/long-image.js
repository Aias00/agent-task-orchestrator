// Lay out the published article in a single column for a readable PNG on phones.
async function createArticlePNG() {
  const width = 900;
  const pad = 52;
  const contentWidth = width - pad * 2;
  const sheet = document.createElement('canvas');
  const ctx = sheet.getContext('2d');
  if (!ctx) throw new Error('Canvas unavailable');

  const article = document.querySelector('article');
  const hero = document.querySelector('.hero');
  const art = hero.querySelector('img');
  const blocks = Array.from(article.querySelectorAll('h2, p, li, figure, .lanes, dt, dd, pre'));
  const pictures = [art, ...article.querySelectorAll('figure img')];
  pictures.forEach(img => { img.loading = 'eager'; });
  await Promise.all(pictures.map(img => img.decode()));

  const commands = [];
  const ink = '#182746';
  const blue = '#29499c';
  const muted = '#48566d';
  let y = pad;
  function type(text, size, opts = {}) {
    const font = (opts.bold ? '700 ' : '400 ') + size +
      'px "PingFang SC","Microsoft YaHei","Noto Sans CJK SC",sans-serif';
    const x = pad + (opts.indent || 0);
    const limit = width - pad - x;
    const lineHeight = Math.ceil(size * 1.55);
    ctx.font = font;
    function line(value) {
      const top = y;
      commands.push(() => {
        ctx.font = font;
        ctx.fillStyle = opts.color || ink;
        ctx.fillText(value.trimEnd(), x, top);
      });
      y += lineHeight;
    }
    for (const paragraph of text.trim().split(/\n/)) {
      let buffer = '';
      for (const token of paragraph.match(/[A-Za-z0-9_.\/-]+|\s+|./gu) || []) {
        if (ctx.measureText(buffer + token).width > limit && buffer) {
          line(buffer);
          buffer = '';
        }
        if (!buffer && !token.trim()) continue;
        for (const character of token) {
          if (buffer && ctx.measureText(buffer + character).width > limit) {
            line(buffer);
            buffer = '';
          }
          buffer += character;
        }
      }
      if (buffer) line(buffer);
    }
    y += opts.after ?? 12;
  }
  function picture(img, maxWidth = contentWidth) {
    const w = Math.min(contentWidth, maxWidth);
    const h = Math.round(w * img.naturalHeight / img.naturalWidth);
    const top = y;
    commands.push(() => ctx.drawImage(img, (width - w) / 2, top, w, h));
    y += h + 16;
  }
  function divider() {
    y += 15;
    const top = y;
    commands.push(() => {
      ctx.fillStyle = '#ccd5e3';
      ctx.fillRect(pad, top, contentWidth, 2);
    });
    y += 27;
  }
  type(hero.querySelector('.eyebrow').innerText.replace(/\s+/g, ' '), 22, {color:blue, bold:true});
  type(hero.querySelector('h1').innerText, 49, {bold:true});
  type(hero.querySelector('.lead').innerText, 28, {color:muted});
  picture(art);
  for (const el of blocks) {
    if (el.tagName === 'H2') {
      divider();
      type(el.textContent, 36, {bold:true});
    } else if (el.tagName === 'FIGURE') {
      picture(el.querySelector('img'));
      type(el.querySelector('figcaption').innerText, 22, {color:muted});
    } else if (el.tagName === 'LI') {
      const number = Array.from(el.parentNode.children).indexOf(el) + 1;
      type(number + '. ' + el.querySelector('strong').innerText, 29, {bold:true, color:blue, after:4});
      type(el.querySelector('span').innerText, 27, {indent:28});
    } else if (el.classList.contains('lanes')) {
      type(Array.from(el.children, column => column.innerText).join('   /   '), 24, {color:blue});
    } else {
      type(el.innerText, 27, {bold:el.matches('.intro, dt, pre'), color:el.matches('dt, pre') ? blue : ink});
    }
  }
  divider();
  type('ATO  /  Agent Task Orchestrator  ·  v2.6.3', 24, {color:blue, bold:true});
  sheet.width = width;
  sheet.height = y + pad;
  ctx.fillStyle = '#fcfbf8';
  ctx.fillRect(0, 0, sheet.width, sheet.height);
  ctx.textBaseline = 'top';
  commands.forEach(draw => draw());
  return new Promise((resolve, reject) => sheet.toBlob(
    blob => blob ? resolve(blob) : reject(new Error('PNG unavailable')), 'image/png'
  ));
}

(() => {
  const dialog = document.getElementById('export-dialog');
  if (!dialog.showModal) return;
  const preview = document.getElementById('export-preview');
  const save = document.getElementById('save-png');
  const status = document.getElementById('export-status');
  const fallback = save.href;
  let pending;
  for (const link of document.querySelectorAll('[data-export]')) {
    link.addEventListener('click', async event => {
      event.preventDefault();
      dialog.showModal();
      status.textContent = '正在排版正文与配图…';
      save.hidden = true;
      try {
        pending ??= createArticlePNG().then(blob => URL.createObjectURL(blob));
        preview.src = save.href = await pending;
        status.textContent = '长图已生成。点击下载，手机也可长按下方图片保存。';
      } catch {
        pending = null;
        preview.src = save.href = fallback;
        status.textContent = '已载入本版完整长图，可下载或长按保存。';
      }
      save.hidden = false;
    });
  }
  dialog.querySelector('[data-close]').addEventListener('click', () => dialog.close());
})();
