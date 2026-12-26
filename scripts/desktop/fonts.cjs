'use strict';

const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { randomUUID } = require('node:crypto');

const latin = ['Consolas', 'Cascadia Mono', 'JetBrains Mono', 'UDEV Gothic'];
const japanese = {
  'BIZ UDGothic': 'BIZ UDゴシック', 'Noto Sans JP': 'Noto Sans JP', 'Yu Gothic': '游ゴシック',
  Meiryo: 'メイリオ', 'MS Gothic': 'ＭＳ ゴシック', 'UD Digi Kyokasho N': 'UD デジタル 教科書体 N',
  'BIZ UDMincho': 'BIZ UD明朝',
};
const defaults = { latin: 'Consolas', japanese: 'BIZ UDGothic', pt: 10.5 };

function validate(value) {
  if (!latin.includes(value?.latin) || typeof value.japanese !== 'string' ||
      !Object.hasOwn(japanese, value.japanese) || !Number.isFinite(value.pt) ||
      value.pt < 7 || value.pt > 24 || !Number.isInteger(value.pt * 2)) {
    throw Error('Invalid font');
  }
  return { latin: value.latin, japanese: value.japanese, pt: value.pt };
}

// The browser origin has a random port each launch. Keep just the three
// preferences on the PC, outside the checkout, sandbox and provider profiles.
function fontStore(dir = path.join(process.env.LOCALAPPDATA || process.env.XDG_CONFIG_HOME ||
    path.join(os.homedir(), '.config'), 'unreal-agent')) {
  const file = path.join(dir, 'desktop-font.json');
  return {
    async load() {
      let value = defaults;
      try {
        value = validate(JSON.parse(await fs.readFile(file, 'utf8')));
      } catch { /* First launch or unreadable settings. Don't prevent startup. */ }
      return { type: 'fonts', latin, japanese, defaults, value };
    },
    async save(input) {
      const value = validate(input);
      await fs.mkdir(dir, { recursive: true, mode: 0o700 });
      const temp = file + '.' + randomUUID();
      try {
        await fs.writeFile(temp, JSON.stringify(value) + '\n', { flag: 'wx', mode: 0o600 });
        await fs.rename(temp, file);
      } finally {
        await fs.unlink(temp).catch(() => {});
      }
      return { type: 'font-saved', value };
    },
  };
}

module.exports = { fontStore };
