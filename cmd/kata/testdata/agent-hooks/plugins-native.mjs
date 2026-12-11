import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import {pathToFileURL} from 'node:url';
const [api,userFile,projectFile,workspace,otherWorkspace,mode]=process.argv.slice(2);
if(api==='amp'&&mode==='single-user-contract-retry'){
 globalThis[Symbol.for('kata.amp.native.plugins.v1')]={
  adapters:new Map(),starts:new Map(),contracts:new Set(),context:new WeakMap()
 };
}
// V2 fixture implements only the published define identity. SDK-backed loading
// is a separate validation; v1 and Amp have no value SDK imports.
if(api==='v2'){
 for(const file of [userFile,projectFile]){
  const pkg=path.join(path.dirname(file),'node_modules/@opencode/plugin');await fs.mkdir(path.dirname(pkg),{recursive:true});
  if(process.env.KATA_NATIVE_PLUGIN_SDK_ROOT){await fs.symlink(path.join(process.env.KATA_NATIVE_PLUGIN_SDK_ROOT,'node_modules/@opencode/plugin'),pkg,'dir');}
  else {await fs.mkdir(pkg);await fs.writeFile(path.join(pkg,'package.json'),JSON.stringify({type:'module',exports:'./index.js'}));await fs.writeFile(path.join(pkg,'index.js'),'export const Plugin={define:p=>p};');}
 }
}
// Node needs an ESM boundary; native Amp/OpenCode load these modules as ESM.
for(const file of [userFile,projectFile])await fs.writeFile(path.join(path.dirname(file),'package.json'),' {"type":"module"}');
// Shrink only the generated v1 lookup timeout so the stall case is fast.
const realSetTimeout=globalThis.setTimeout;
globalThis.setTimeout=(fn,ms,...rest)=>realSetTimeout(fn,ms===10000?50:ms,...rest);
const user=await import(pathToFileURL(userFile));const project=await import(pathToFileURL(projectFile));
async function sessionInfo(id){
 if(id==='lookup-failure')throw new Error('native lookup failed');
 if(id==='lookup-missing')return undefined;
 if(id==='lookup-stall')return new Promise(()=>{});
 if(id==='lookup-late-reject')return new Promise((_,reject)=>realSetTimeout(()=>reject(new Error('late lookup failure')),80));
 return {id,parentID:id==='child-session'||id==='both-child'?'native-session':undefined,location:{directory:id==='other-session'?otherWorkspace:workspace}};
}
const lookups=new Map();
const v1Client={session:{get:async input=>{assert.ok(input.path.id);lookups.set(input.path.id,(lookups.get(input.path.id)||0)+1);assert.equal(input.query.directory,workspace);return {data:await sessionInfo(input.path.id)}}}};
const registrations=[];let cleanup;let releaseContext;let pendingSetup;
if(api==='amp'){
 function load(mod){const hooks=new Map();mod.default({on:(name,fn)=>hooks.set(name,fn),helpers:{filePathFromURI:u=>new URL(String(u)).pathname}});registrations.push(hooks)}
 load(user);
}else if(api==='v1'){
 registrations.push(await user.KataPlugin({directory:workspace,client:v1Client}));if(mode!=='project-unloaded')registrations.push(await project.KataPlugin({directory:workspace,client:v1Client}));
}else{
 for(const mod of mode==='project-unloaded'?[user]:[user,project]){
  const hooks=new Map();const setup=mod.default.setup({location:{directory:'/wrong/location'},session:{get:async({sessionID})=>{
   if(mod===project&&mode==='project-context-lookup-failure')throw new Error('native lookup failed');
   return sessionInfo(sessionID);
  },hook:async(name,fn)=>{
   if(mod===project&&mode==='project-pending-context'&&name==='context')await new Promise(resolve=>releaseContext=resolve);
   hooks.set(name,fn);return{dispose:async()=>hooks.delete(name)}}}});
  if(mod===project&&mode==='project-pending-context'){pendingSetup=setup;await new Promise(resolve=>setImmediate(resolve));}else cleanup=await setup;
  registrations.push(hooks)
 }

}
async function start(id){
 for(const h of registrations){if(api==='amp')await h.get('session.start')?.({thread:{id}},{$:async()=>({exitCode:0,stdout:workspace+'\n',stderr:''}),system:{}});
 else if(api==='v1')await h['chat.message']?.({sessionID:id},{});else await h.get('prompt')?.({sessionID:id,prompt:{text:'hello'}})}
}
async function contextMessages(id){
 const system=api==='v2'?[{type:'text',text:'authored'}]:['authored'];let messages=[];
 for(const h of registrations){if(api==='amp'){const r=await h.get('agent.start')?.({thread:{id}},{$:async()=>({exitCode:0,stdout:workspace+'\n',stderr:''}),system:{}});if(r?.message){assert.equal(r.message.display,false);messages.push(r.message.content)}}
 else if(api==='v1')await h['experimental.chat.system.transform']?.({sessionID:id},{system});else await h.get('context')?.({sessionID:id,system})}
 if(api!=='amp'){assert.deepEqual(system[0],api==='v2'?{type:'text',text:'authored'}:'authored');messages=system.slice(1).map(s=>typeof s==='string'?s:s.text)}
 return messages;
}
async function prompt(id){const messages=await contextMessages(id);assert.equal(messages.length,1,'one selected context contribution');return messages[0];}
if(mode==='project-context-lookup-failure'){
 const system=[{type:'text',text:'authored'}];
 await registrations[0].get('context')({sessionID:'other-session',system});
 assert.match(system[1].text,/contract:source/);assert.match(system[1].text,/fresh request/);
 const before=[...system];
 await registrations[1].get('context')({sessionID:'other-session',system});
 assert.deepEqual(system,before,'an unresolved adapter must preserve another adapter context');
 const unresolved=[{type:'text',text:'authored'}];
 await registrations[0].get('context')({sessionID:'lookup-failure',system:unresolved});
 assert.deepEqual(unresolved,[{type:'text',text:'authored'}],'unresolved workspace leaves authored context unchanged');
 if(cleanup)await cleanup();
}else if(mode==='large-contract'||mode==='oversized-contract'){
 const context=await prompt('native-session');
 if(mode==='large-contract')assert.ok(context.includes('x'.repeat(Number(process.env.KATA_PLUGIN_CONTRACT_SIZE))), 'large contract response was not preserved in the prompt context');
 else assert.ok(context.includes('Kata contract context is unavailable for this prompt.'), 'oversized contract response should fall back without crashing the plugin host');
 if(cleanup)await cleanup();
}else{
if(pendingSetup){assert.match(await prompt('native-session'),/fresh request/);releaseContext();cleanup=await pendingSetup;}
await start('native-session');await start('native-session');
if(api!=='amp'){
 const attentionCalls=async()=>{const calls=(await fs.readFile(process.env.KATA_PLUGIN_LOG,'utf8')).trim().split('\n').map(JSON.parse);return calls.filter(c=>c.args.includes('attention-native'));};
 const parentCalls=await attentionCalls();assert.equal(parentCalls.length,1);
 await start('child-session');await start('lookup-failure');await start('lookup-missing');
 assert.deepEqual(await attentionCalls(),parentCalls,'child or unresolved sessions cannot replace parent attention ownership');
 assert.deepEqual(await contextMessages('child-session'),[],'a child session gets neither the contract nor the inbox');
 if(api==='v1'){
  for(const id of ['lookup-failure','lookup-missing'])assert.match(await prompt(id),/contract:source/,'an unresolved v1 lookup keeps the contract');
  // A session's parent never changes: resolved sessions are looked up once
  // across every loaded plugin; failed, missing and stalled lookups are retried.
  for(let i=0;i<3;i++)assert.match(await prompt('cache-root'),/contract:source/,'a cached root session keeps the contract');
  assert.equal(lookups.get('cache-root'),1,'a resolved root session is looked up once');
  const childBefore=lookups.get('child-session');
  for(let i=0;i<3;i++)assert.deepEqual(await contextMessages('child-session'),[]);
  assert.equal(lookups.get('child-session'),childBefore,'a child session already looked up is not looked up again');
  for(const id of ['lookup-failure','lookup-missing']){
   const before=lookups.get(id);await prompt(id);const mid=lookups.get(id);await prompt(id);
   assert.ok(mid>before&&lookups.get(id)>mid,'an unresolved lookup is not cached: '+id);
  }
  let last=0;
  for(let i=0;i<2;i++){
   assert.match(await prompt('lookup-stall'),/contract:source/,'a stalled lookup keeps the contract after the timeout');
   assert.ok(lookups.get('lookup-stall')>last,'a stalled lookup is not cached');last=lookups.get('lookup-stall');
  }
  const attentionBefore=await attentionCalls();
  const stallBefore=lookups.get('lookup-stall');await start('lookup-stall');
  assert.equal(lookups.get('lookup-stall'),stallBefore+1,'one prompt costs one stalled lookup, however many plugins are loaded');
  assert.deepEqual(await attentionCalls(),attentionBefore,'a stalled lookup claims no attention');
  const rejections=[];const onRejection=e=>rejections.push(e);process.on('unhandledRejection',onRejection);
  assert.match(await prompt('lookup-late-reject'),/contract:source/,'a lookup that fails after the timeout keeps the contract');
  await new Promise(resolve=>realSetTimeout(resolve,150));process.off('unhandledRejection',onRejection);
  assert.deepEqual(rejections,[],'a lookup that loses the timeout race leaves no unhandled rejection');
  if(mode==='both'){
   await contextMessages('both-child');await start('both-child');
   assert.equal(lookups.get('both-child'),1,'user and project plugins share one lookup');
  }
  const system=['authored'];for(const h of registrations)await h['experimental.chat.system.transform']?.({},{system});
  assert.match(system.slice(1).join('\n'),/contract:source/,'a v1 transform without a session id keeps the contract');
 }
}
if(api==='amp'&&mode==='single-user-contract-retry'){
 const concurrent=await Promise.all([prompt('native-session'),prompt('native-session')]);
 assert.equal(concurrent.filter(text=>text.includes('contract:source')).length,0,'a failed read contributes no contract');
 assert.match(concurrent.join('\n'),/unavailable/,'the failed first read is reported');
 const callsAfterConcurrent=(await fs.readFile(process.env.KATA_PLUGIN_LOG,'utf8')).trim().split('\n').map(JSON.parse);
 assert.equal(callsAfterConcurrent.filter(call=>call.args.includes('agent-contract-hook')).length,1,'concurrent prompts share one in-flight contract read');
 const retried=await prompt('native-session');
 assert.match(retried,/contract:source \$\(touch bad\) `echo bad`; spaced/,'a later prompt retries and delivers the recovered contract');
 const callsAfterRetry=(await fs.readFile(process.env.KATA_PLUGIN_LOG,'utf8')).trim().split('\n').map(JSON.parse);
 assert.equal(callsAfterRetry.filter(call=>call.args.includes('agent-contract-hook')).length,2,'the failed read is retried once');
}else{
 const first=await prompt('native-session');assert.match(first,/contract:source \$\(touch bad\) `echo bad`; spaced/);assert.match(first,/fresh request/);
 await fs.writeFile(process.env.KATA_PLUGIN_STATE,'');const second=await prompt('native-session');assert.doesNotMatch(second,/fresh request/);
 if(api==='amp')assert.doesNotMatch(second,/contract:source/,'Amp contract only once per thread');else assert.match(second,/contract:source/);
 await fs.writeFile(process.env.KATA_PLUGIN_STATE,'fail');const third=await prompt('native-session');assert.doesNotMatch(third,/fresh request/);assert.match(third,/unavailable/);
}
// Exercise real turn/idle/deletion event shapes before launcher cleanup. None
// of these signals establishes terminal ownership of the native host.
for(const hooks of registrations){
 if(api==='amp')await hooks.get('agent.end')?.({thread:{id:'native-session'},status:'done'},{});
 if(api==='v1'){
  await hooks.event?.({event:{type:'session.idle',properties:{sessionID:'native-session'}}});
  await hooks.event?.({event:{type:'session.deleted',properties:{info:{id:'native-session'}}}});
 }
}
process.env.KATA_REF='spoke-project#other';
if(api==='v2'){await start('other-session');await prompt('other-session');}
else if(api==='v1'){const other=await user.KataPlugin({directory:otherWorkspace,client:{session:{get:async input=>{assert.equal(input.query.directory,otherWorkspace);return {data:await sessionInfo(input.path.id)}}}}});await other['chat.message']?.({sessionID:'other-session'},{});const system=['other authored'];await other['experimental.chat.system.transform']?.({sessionID:'other-session'},{system});assert.equal(system.length,2,'separate v1 workspace receives user contract');}
else {await start('other-session');await prompt('other-session');}
if(cleanup)await cleanup();
const calls=(await fs.readFile(process.env.KATA_PLUGIN_LOG,'utf8')).trim().split('\n').map(JSON.parse);
const starts=calls.filter(c=>c.args.includes('attention-native'));assert.equal(starts.length,2);assert.ok(starts.every(c=>c.args.includes('start')&&!c.args.includes('end')));
for(const [index,c] of starts.entries()){const nativeWorkspace=index===1&&api!=='amp'?otherWorkspace:workspace;assert.equal(c.cwd,nativeWorkspace);assert.equal(c.args[c.args.indexOf('--workspace')+1],nativeWorkspace);assert.equal(c.args[c.args.indexOf('--host-pid')+1],String(api==='amp'?process.ppid:process.pid));assert.ok(c.args.includes('--ref'));}
assert.equal(starts[0].args[starts[0].args.indexOf('--ref')+1],'spoke-project#abc4');
for(const c of calls.filter(c=>c.args.includes('agent-contract-hook')||c.args.includes('inbox'))){assert.ok([workspace,otherWorkspace].includes(c.args[c.args.indexOf('--workspace')+1]));assert.equal(c.server,'http://127.0.0.1:7777');if(c.args.includes('inbox'))assert.equal(c.args[c.args.indexOf('--for')+1],'actor/worker');}
assert.equal(await fs.stat(path.join(workspace,'bad')).then(()=>true,()=>false),false);
}
console.log('native plugin fixture passed');
