// Copyright 2026 The pushgateway-ttl-proxy Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command pushgateway-ttl-proxy is a read-only scrape proxy for Prometheus
// Pushgateway that omits metric families older than a configured TTL.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/alecthomas/kingpin/v2"
	"github.com/prometheus/common/version"
)

func main() {
	app := kingpin.New(
		filepath.Base(os.Args[0]),
		"A read-only scrape proxy for Prometheus Pushgateway that omits metric families older than a configured TTL.",
	).UsageWriter(os.Stdout)
	app.Version(version.Print("pushgateway-ttl-proxy"))
	app.HelpFlag.Short('h')
	kingpin.MustParse(app.Parse(os.Args[1:]))

	fmt.Fprintln(os.Stderr, "serving is not implemented yet")
	os.Exit(1)
}
