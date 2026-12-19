'use strict';
const assert=require('node:assert/strict'),fs=require('fs'),vm=require('vm');
const sandbox=vm.createContext({});
for(const file of ['disk-capacity','usage'])vm.runInContext(fs.readFileSync('dist/'+file+'.js','utf8'),sandbox);
const usage=vm.runInContext('Usage',sandbox);
const entries=Array.from({length:100},(_,i)=>({name:String(i),kind:'directory',allocated:i}));
const total=entries.reduce((sum,row)=>sum+row.allocated,4096);
const items=usage.segments({entries,allocated:total});
assert.equal(items.length,7);
assert.equal(items[0].name,'99');
assert.equal(items.reduce((s,r)=>s+r.allocated,0),total);
const name='"><b>&';
const data={allocated:8192,entries:[{name,allocated:4096,kind:'directory'}]};
for(const html of [usage.chart(data),usage.files(data.entries,data)]){
  assert(!html.includes(name));
  assert(html.includes('&lt;b&gt;'));
  assert(html.includes('50%'));
}
assert(!usage.chart({allocated:0,entries:[]}).includes('NaN'));
assert(usage.files([{name:'link',kind:'symlink'}],data).includes('—'));
