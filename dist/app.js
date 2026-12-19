'use strict';
const $ = id => document.getElementById(id);
const {esc,fmt}=DiskCapacity;
function message(text) { $('message').textContent = text; $('message').hidden = !text; }
