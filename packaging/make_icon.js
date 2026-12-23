// 把 icon.svg 渲染成 AppIcon.icns（需要 playwright）。图标改了以后运行一次：
//   node packaging/make_icon.js
const { chromium } = require('playwright');
const fs = require('fs'), path = require('path');

const TYPES = [['icp4', 16], ['icp5', 32], ['icp6', 64], ['ic07', 128], ['ic08', 256], ['ic09', 512], ['ic10', 1024],
  ['ic11', 32], ['ic12', 64], ['ic13', 256], ['ic14', 512]];

(async () => {
  const svg = fs.readFileSync(path.join(__dirname, 'icon.svg'), 'utf8');
  const browser = await chromium.launch();
  const png = {};
  for (const size of new Set(TYPES.map((t) => t[1]))) {
    const page = await browser.newPage({ viewport: { width: size, height: size } });
    await page.setContent(`<style>html,body{margin:0;background:transparent}svg{display:block;width:${size}px;height:${size}px}</style>${svg}`);
    png[size] = await page.screenshot({ omitBackground: true });
    await page.close();
  }
  await browser.close();
  const parts = TYPES.map(([type, size]) => {
    const head = Buffer.alloc(8);
    head.write(type, 0, 'ascii');
    head.writeUInt32BE(png[size].length + 8, 4);
    return Buffer.concat([head, png[size]]);
  });
  const body = Buffer.concat(parts);
  const head = Buffer.alloc(8);
  head.write('icns', 0, 'ascii');
  head.writeUInt32BE(body.length + 8, 4);
  fs.writeFileSync(path.join(__dirname, 'AppIcon.icns'), Buffer.concat([head, body]));
  if (process.argv[2]) fs.writeFileSync(process.argv[2], png[256]);
  console.log('AppIcon.icns', body.length + 8, 'bytes');
})();
