package widgets

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"github.com/pebble-dev/bobby-assistant/service/assistant/config"
	"github.com/pebble-dev/bobby-assistant/service/assistant/query"
	"github.com/pebble-dev/bobby-assistant/service/assistant/quota"
	"github.com/pebble-dev/bobby-assistant/service/assistant/util"
	"github.com/pebble-dev/bobby-assistant/service/assistant/util/pbi"
	gmaps "googlemaps.github.io/maps"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"strconv"
	"strings"
)

var tracer = otel.Tracer("github.com/pebble-dev/bobby-assistant/service/assistant/widgets")

//go:embed google2bit.png
var googleLogo2BitBytes []byte
var googleLogo2Bit image.Image

//go:embed google1bit.png
var googleLogo1BitBytes []byte
var googleLogo1Bit image.Image

// This is a single blue pixel with the magic 16-bit colour rgb(2827, 5911, 56540)
const locationPixelURL = "https://storage.googleapis.com/bobby-assets/user-location-pixel.png"

// This is black circle that looks similar to the image rendered by the watch for the
// user location marker.
const destinationDotURL = "https://storage.googleapis.com/bobby-assets/destination-dot.png"

var mapClient *gmaps.Client

func init() {
	var err error
	c := config.GetConfig()
	mapClient, err = gmaps.NewClient(gmaps.WithAPIKeyAndSignature(c.GoogleMapsStaticKey, c.GoogleMapsStaticSecret))
	if err != nil {
		panic(err)
	}
	googleLogo2Bit, err = png.Decode(bytes.NewReader(googleLogo2BitBytes))
	if err != nil {
		panic(err)
	}
	googleLogo1Bit, err = png.Decode(bytes.NewReader(googleLogo1BitBytes))
	if err != nil {
		panic(err)
	}
}

type MapWidget struct {
	Image         string `json:"image"`
	Height        int16  `json:"height"`
	Width         int16  `json:"width"`
	UserLocationX int16  `json:"user_location_x"`
	UserLocationY int16  `json:"user_location_y"`
}

func poiWidget(ctx context.Context, qt *quota.Tracker, markerString, includeLocationString string) (*MapWidget, error) {
	includeLocation := strings.EqualFold(includeLocationString, "true")
	markers := make(map[string]util.Coords)
	threadContext := query.ThreadContextFromContext(ctx)
	poiInfo := threadContext.ContextStorage.POIs
	// Sometimes the model decides to quote random parts of the string, I don't know.
	markerString = strings.ReplaceAll(markerString, "\"", "")
	for _, marker := range strings.Split(markerString, ",") {
		parts := strings.Split(marker, ":")
		if len(parts) != 2 {
			continue
		}
		idxStr := parts[0]
		name := strings.TrimSpace(parts[1])
		idx, err := strconv.Atoi(strings.TrimSpace(idxStr))
		if err != nil {
			log.Printf("Error parsing index %s: %v", idxStr, err)
			continue
		}
		if idx < 0 || idx >= len(poiInfo) {
			log.Printf("Index %d out of range for POI results", idx)
			continue
		}
		poi := poiInfo[idx]
		markers[name] = poi.Coordinates
	}
	var userLocation *util.Coords
	if includeLocation {
		l := query.LocationFromContext(ctx)
		if l != nil {
			userLocation = &util.Coords{
				Latitude:  l.Lat,
				Longitude: l.Lon,
			}
		}
	}
	if err := qt.ChargeUserOrGlobalQuota(ctx, "gmap_static", 10000, quota.MapImageCredits); err != nil {
		return nil, err
	}
	mapImage, err := generateMap(ctx, markers, userLocation)
	if err != nil {
		// Handle error
		return nil, err
	}
	userX, userY := findUserLocation(mapImage)
	if query.SupportsColourFromContext(ctx) {
		mapImage = lowColour(mapImage)
	} else {
		mapImage = monochrome(mapImage)
	}
	mapImageBase64, err := encodeImageToBase64(mapImage)
	return &MapWidget{
		Image:         mapImageBase64,
		Height:        int16(mapImage.Bounds().Dy()),
		Width:         int16(mapImage.Bounds().Dx()),
		UserLocationX: int16(userX),
		UserLocationY: int16(userY),
	}, nil
}

func routeWidget(ctx context.Context, qt *quota.Tracker) (*MapWidget, error) {
	threadContext := query.ThreadContextFromContext(ctx)
	routeInfo := threadContext.ContextStorage.LastRoute
	if routeInfo == nil {
		return nil, fmt.Errorf("no route information available")
	}
	if err := qt.ChargeUserOrGlobalQuota(ctx, "gmap_static", 10000, quota.MapImageCredits); err != nil {
		return nil, err
	}
	mapImage, err := generateRouteMap(ctx, routeInfo["route"].(map[string]any)["polyline"].(map[string]any)["PolylineType"].(map[string]any)["EncodedPolyline"].(string))
	if err != nil {
		return nil, err
	}
	userX, userY := findUserLocation(mapImage)
	if query.SupportsColourFromContext(ctx) {
		mapImage = lowColour(mapImage)
	} else {
		mapImage = monochrome(mapImage)
	}
	mapImageBase64, err := encodeImageToBase64(mapImage)
	if err != nil {
		return nil, err
	}
	return &MapWidget{
		Image:         mapImageBase64,
		Height:        int16(mapImage.Bounds().Dy()),
		Width:         int16(mapImage.Bounds().Dx()),
		UserLocationX: int16(userX),
		UserLocationY: int16(userY),
	}, nil
}

func generateRouteMap(ctx context.Context, polyline string) (image.Image, error) {
	ctx, span := tracer.Start(ctx, "generate_route_map")
	defer span.End()
	lineLocations, err := gmaps.DecodePolyline(polyline)
	if err != nil {
		decodeErr := fmt.Errorf("error decoding polyline: %w", err)
		span.RecordError(decodeErr)
		span.SetStatus(codes.Error, decodeErr.Error())
		return nil, decodeErr
	}

	mapMarkers := []gmaps.Marker{
		{
			Location: []gmaps.LatLng{lineLocations[len(lineLocations)-1]},
			CustomIcon: gmaps.CustomIcon{
				IconURL: destinationDotURL,
				Anchor:  "center",
			},
		},
		{
			Location: []gmaps.LatLng{lineLocations[0]},
			CustomIcon: gmaps.CustomIcon{
				IconURL: locationPixelURL,
				Anchor:  "center",
			},
		},
	}

	screenWidth := query.ScreenWidthFromContext(ctx)
	screenHeight := query.ScreenHeightFromContext(ctx)
	if screenWidth == 0 {
		screenWidth = 144
	}

	widgetHeight := 100
	if screenWidth >= 168 {
		widgetHeight = 140
	}
	// Assuming that screen with equal width and height is round
	if screenWidth == screenHeight {
		widgetHeight = screenHeight
	}

	request := gmaps.StaticMapRequest{
		Size:    fmt.Sprintf("%dx%d", screenWidth, widgetHeight),
		Format:  "png8",
		MapType: "roadmap",
		MapId:   config.GetConfig().GoogleMapsStaticMapId,
		Markers: mapMarkers,
		Paths: []gmaps.Path{{
			Weight:   5,
			Color:    "0x000000FF",
			Location: lineLocations,
		}},
	}
	return mapClient.StaticMap(ctx, &request)
}

func generateMap(ctx context.Context, markers map[string]util.Coords, userLocation *util.Coords) (image.Image, error) {
	// For legal reasons, we *must* use Google Maps here - we're obliged to use it as long as we're using Google's
	// Places API.
	ctx, span := tracer.Start(ctx, "generate_poi_map")
	defer span.End()
	var mapMarkers []gmaps.Marker
	for name, coords := range markers {
		mapMarkers = append(mapMarkers, gmaps.Marker{
			Location: []gmaps.LatLng{{
				Lat: coords.Latitude,
				Lng: coords.Longitude,
			}},
			Label: name,
			Color: "0x555555",
			Size:  "mid",
		})
	}
	if userLocation != nil {
		mapMarkers = append(mapMarkers, gmaps.Marker{
			Location: []gmaps.LatLng{{
				Lat: userLocation.Latitude,
				Lng: userLocation.Longitude,
			}},
			CustomIcon: gmaps.CustomIcon{
				// This is a single blue pixel with the magic 16-bit colour rgb(2827, 5911, 56540)
				IconURL: locationPixelURL,
				Anchor:  "center",
			},
		})
	}

	screenWidth := query.ScreenWidthFromContext(ctx)
	screenHeight := query.ScreenHeightFromContext(ctx)
	if screenWidth == 0 {
		screenWidth = 144
	}

	widgetHeight := 100
	if screenWidth >= 168 {
		widgetHeight = 140
	}
	// Assuming that screen with equal width and height is round
	if screenWidth == screenHeight {
		widgetHeight = screenHeight
	}

	request := gmaps.StaticMapRequest{
		Size:    fmt.Sprintf("%dx%d", screenWidth, widgetHeight),
		Format:  "png8",
		MapType: "roadmap",
		MapId:   config.GetConfig().GoogleMapsStaticMapId,
		Markers: mapMarkers,
	}
	return mapClient.StaticMap(ctx, &request)
}

func findUserLocation(img image.Image) (x, y int) {
	// Find the user location in the image
	bounds := img.Bounds()
	for y := 0; y < bounds.Max.Y; y++ {
		for x := 0; x < bounds.Max.X; x++ {
			c := img.At(x, y)
			r, g, b, a := c.RGBA()
			// This is the colour of the magic pixel we put on the map to mark the user's location.
			if r == 2827 && g == 5911 && b == 56540 && a == 65535 {
				return x, y
			}
		}
	}
	return 0, 0
}

func encodeImageToBase64(img image.Image) (string, error) {
	// Convert the image to a base64 string
	buf := bytes.Buffer{}
	err := pbi.Encode(&buf, img)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func monochrome(img image.Image) image.Image {
	p := color.Palette{color.White, color.Black}
	newImg := image.NewPaletted(img.Bounds(), p)
	for y := 0; y < img.Bounds().Max.Y; y++ {
		for x := 0; x < img.Bounds().Max.X; x++ {
			c := img.At(x, y)
			if shouldDither(c) {
				if x%2 != y%2 {
					newImg.Set(x, y, color.White)
				} else {
					newImg.Set(x, y, color.Black)
				}
			} else if closeToBlack(c) {
				newImg.Set(x, y, color.Black)
			} else {
				newImg.Set(x, y, color.White)
			}
		}
	}
	if img.Bounds().Max.X <= 168 {
		stampLogo(newImg, googleLogo1Bit)
	}
	return newImg
}

func lowColour(img image.Image) image.Image {
	p := color.Palette{color.White, color.Black, color.Gray{0x55}, color.Gray{0xaa}}
	newImg := image.NewPaletted(img.Bounds(), p)
	for y := 0; y < img.Bounds().Max.Y; y++ {
		for x := 0; x < img.Bounds().Max.X; x++ {
			c := img.At(x, y)
			if shouldDither(c) {
				newImg.Set(x, y, color.Gray{0xaa})
			} else {
				newImg.Set(x, y, greyTo2BitGrey(c))
			}
		}
	}
	if img.Bounds().Max.X <= 168 {
		stampLogo(newImg, googleLogo2Bit)
	}
	return newImg
}

func stampLogo(img *image.Paletted, logo image.Image) {
	// slap the black and white version of the Google logo over the existing one
	topCorner := image.Pt(7, img.Bounds().Max.Y-17)
	targetImageRect := image.Rect(topCorner.X, topCorner.Y, topCorner.X+logo.Bounds().Dx(), topCorner.Y+logo.Bounds().Dy())
	draw.Draw(img, targetImageRect, logo, image.Point{0, 0}, draw.Over)
}

func greyTo2BitGrey(c color.Color) color.Color {
	y := color.GrayModel.Convert(c).(color.Gray).Y
	switch {
	case y <= 0x2a:
		return color.Gray{0x00}
	case y <= 0x7f:
		return color.Gray{0x55}
	case y <= 0xd4:
		return color.Gray{0xaa}
	default:
		return color.Gray{0xff}
	}
}

func closeToBlack(c color.Color) bool {
	r, _, _, _ := c.RGBA()
	return r <= 0x8FFF
}

func shouldDither(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	// This is the magic colour we use to indicate a region that should be dithered. It's just off a mid-grey, so the
	// antialiasing against it looks about right, but it's not a colour that can ever naturally occur.
	return r == 42148 && g == 43176 && b == 43690
}
