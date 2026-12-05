# Dice example

This is the foundation example for [Getting Started](https://opentelemetry.io/docs/languages/go/getting-started/) with OpenTelemetry.

Below, you will see instructions on how to run this application, either with or without instrumentation.

## Usage

The `run.sh` script accepts one argument to determine which example to run:

- `uninstrumented`
- `instrumented`

Both the instrumented and uninstrumented versions accept an environment variable, `APPLICATION_PORT` (defaults to `8080`).

### Endpoints

Once the application is running, you can roll the dice by sending a request to `/rolldice`:

```http
GET /rolldice
```

#### Query Parameters

- `player` *(optional)*: The name of the player rolling the dice (e.g., `/rolldice?player=Arun`).
- `rolls` *(optional)*: A single integer from 1 through 1,000, written with ASCII decimal digits (e.g., `/rolldice?rolls=3`).
  Leading zeros are allowed. Omitting the parameter defaults to one roll.
  Invalid roll counts return HTTP 400 with a JSON error message.
  The app ignores malformed optional query parameters.

**Note:** The `/rolldice/{player}` path parameter has been removed. Use the `player` query parameter on `/rolldice` instead.

Send `GET /fail` to simulate a server failure. It returns an empty HTTP 500 response and emits an error log.
The instrumented version also records the failure on a dedicated span and sets `http.route` to `/fail` on the server span.

Unsupported methods on either endpoint return HTTP 405 with an `Allow` header and a JSON error message, which the app also logs at WARN level.

### Running the Uninstrumented Example

The uninstrumented example is a very simple dice application, without OpenTelemetry instrumentation.

To run the uninstrumented example, execute:

```bash
./run.sh uninstrumented
```

### Running the Instrumented Example

The instrumented example is exactly the same application, which includes OpenTelemetry instrumentation.

To run the instrumented example, execute:

```bash
./run.sh instrumented
```
