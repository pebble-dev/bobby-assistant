package functions

import "go.opentelemetry.io/otel"

var tracer = otel.Tracer("github.com/pebble-dev/bobby-assistant/service/assistant/functions")
