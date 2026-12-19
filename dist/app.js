'use strict';
const $ = id => document.getElementById(id);
const {esc,fmt}=DiskCapacity;
const diskFilesystems = DiskCapacity.filesystems;
const containerStates = {running:'运行中',exited:'已停止',created:'未启动',paused:'已暂停',restarting:'重启中',removing:'移除中',dead:'异常'};
const {percent,percentLabel} = DiskCapacity;
function message(text) { $('message').textContent = text; $('message').hidden = !text; }
