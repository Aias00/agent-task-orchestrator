const copyButton = document.getElementById('copy-promo');
const copyStatus = document.getElementById('copy-status');
const copyFallback = document.getElementById('copy-fallback');

copyButton.hidden = false;
copyButton.addEventListener('click', async () => {
  const message = document.getElementById('promo-copy').textContent.trim();
  const releaseURL = document.getElementById('share').dataset.releaseUrl;
  const text = message + '\n\n' + releaseURL;
  copyFallback.hidden = true;
  try {
    await navigator.clipboard.writeText(text);
    copyStatus.textContent = '宣传文字和 GitHub 版本地址已复制。';
  } catch {
    copyFallback.value = text;
    copyFallback.hidden = false;
    copyFallback.focus();
    copyFallback.select();
    copyStatus.textContent = '请复制选中的文字和版本地址。';
  }
});
