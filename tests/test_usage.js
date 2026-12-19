'use strict';
const assert=require('node:assert/strict'),fs=require('fs'),vm=require('vm');
const sandbox=vm.createContext({});
for(const file of ['disk-capacity','usage'])vm.runInContext(fs.readFileSync('dist/'+file+'.js','utf8'),sandbox);
const usage=vm.runInContext('Usage',sandbox);
const entries=Array.from({length:100},(_,i)=>({name:'dir'+i,kind:'directory',allocated:i+1}));
const chart=usage.chart({entries,allocated:6000});
assert.equal(chart.match(/class="usage-key"/g).length,7);
assert(chart.includes('dir99') && !chart.includes('dir93'));
assert(chart.includes('其他及目录自身') && chart.includes('5.29 KiB'));
const name='"><b>&';
const data={allocated:8192,entries:[{name,allocated:4096,kind:'directory'}]};
for(const html of [usage.chart(data),usage.files(data.entries,data)]){
  assert(!html.includes(name));
  assert(html.includes('&lt;b&gt;'));
  assert(html.includes('50%'));
}
assert(!usage.chart({allocated:0,entries:[]}).includes('NaN'));
assert(usage.files([{name:'link',kind:'symlink'}],data).includes('—'));
