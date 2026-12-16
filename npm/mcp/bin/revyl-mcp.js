#!/usr/bin/env node
'use strict';

process.argv.splice(2, 0, 'mcp', 'serve');
require('@revyl/cli/bin/revyl.js');
