import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import fs from 'node:fs';
import {syncBuiltinESMExports} from 'node:module';
import {pathToFileURL} from 'node:url';
import {promisify} from 'node:util';

const [plugin,workspace,contract]=process.argv.slice(2);
// Verify the plugin's contract timeout without racing slow Windows cold-start
// of the freshly built kata executable against the 1200ms execFile kill timer.
// The test server holds the telemetry response open until this script exits, so
// a hook that waits for telemetry still hangs the command.
const realExecFile=childProcess.execFile;
const realExecFileAsync=promisify(realExecFile);
const observedExecs=[];
function stripTimeoutAndRecord(args,options) {
 const opts=options??{};
 observedExecs.push({args:[...args],timeout:opts.timeout,windowsHide:opts.windowsHide,maxBuffer:opts.maxBuffer});
 const {timeout:_ignored,...unbounded}=opts;
 return unbounded;
}
function observedExecFile(file,args,options,callback) {
 return realExecFile.call(this,file,args,stripTimeoutAndRecord(args,options),callback);
}
observedExecFile[promisify.custom]=function observedExecFileAsync(file,args,options) {
 return realExecFileAsync(file,args,stripTimeoutAndRecord(args,options));
};
childProcess.execFile=observedExecFile;
syncBuiltinESMExports();

const registrations=new Map();
const api={config:{plugins:{entries:{'kata-hooks-user':{enabled:true,hooks:{allowConversationAccess:true}}}}},on:(name,handler)=>registrations.set(name,handler),registerService(){}};
const mod=await import(pathToFileURL(plugin));mod.default.register(api);
const ctx={agentId:'example-agent',sessionId:'one',sessionKey:'agent:example-agent:main',workspaceDir:workspace,hookInvocation:{assertActive(){}}};
const prompt=await registrations.get('before_prompt_build')({prompt:'work',messages:[]},ctx);
assert.equal(prompt.prependSystemContext,fs.readFileSync(contract,'utf8'));
assert.equal(observedExecs.length,1);
assert.deepEqual(observedExecs[0].args,['agent-contract-hook']);
assert.equal(observedExecs[0].timeout,1200);
assert.equal(observedExecs[0].windowsHide,true);
assert.equal(observedExecs[0].maxBuffer,16*1024*1024);
