// Copyright 2025 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package functions

import (
	"context"
	"fmt"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"github.com/pebble-dev/bobby-assistant/service/assistant/llm"
	"github.com/pebble-dev/bobby-assistant/service/assistant/query"
	"github.com/pebble-dev/bobby-assistant/service/assistant/quota"
	"github.com/pebble-dev/bobby-assistant/service/assistant/util"
	"github.com/pebble-dev/bobby-assistant/service/assistant/util/mapbox"
	"github.com/umahmood/haversine"
	"google.golang.org/api/places/v1"
	"log"
	"strings"
)

type POIResponse struct {
	Results []util.POI
	Warning string `json:"CriticalRequirement,omitempty"`
}

func init() {
	f := false
	t := true
	registerFunction(Registration{
		Definition: llm.FunctionDeclaration{
			Name:        "poi",
			Description: "Look up points of interest near the user's location (or another named location).",
			Parameters: &llm.Schema{
				Type:     llm.TypeObject,
				Nullable: &f,
				Properties: map[string]*llm.Schema{
					"query": {
						Type:        llm.TypeString,
						Description: "The search query to use to find points of interest. Could be a name (e.g. \"McDonald's\"), a category (e.g. \"restaurant\" or \"pizza\"), or another search term.",
						Nullable:    &f,
					},
					"location": {
						Type:        llm.TypeString,
						Description: "The name of the location to search near. If not provided, the user's current location will be used. Assume that no location should be provided unless explicitly requested: not providing one results in more accurate answers.",
						Nullable:    &t,
					},
					"languageCode": {
						Type:        llm.TypeString,
						Description: "The language code (e.g. `es` or `pt-BR`) to use for the search results.",
					},
				},
				Required: []string{"query", "languageCode"},
			},
		},
		Fn:        searchPoi,
		Thought:   searchPoiThought,
		InputType: util.POIQuery{},
	})
}

func searchPoiThought(args any) string {
	poiQuery := args.(*util.POIQuery)
	if poiQuery.Location != "" {
		location, _, _ := strings.Cut(poiQuery.Location, ",")
		return fmt.Sprintf("Looking for %s near %s...", poiQuery.Query, location)
	}
	return fmt.Sprintf("Looking for %s nearby...", poiQuery.Query)
}

func searchPoi(ctx context.Context, quotaTracker *quota.Tracker, args any) any {
	ctx, span := tracer.Start(ctx, "search_poi")
	defer span.End()
	threadContext := query.ThreadContextFromContext(ctx)
	poiQuery := args.(*util.POIQuery)
	if threadContext.ContextStorage.PoiQuery != nil && poiQuery.Equal(threadContext.ContextStorage.PoiQuery) {
		log.Printf("Reusing the POI results from before.")
		return &POIResponse{
			Results: threadContext.ContextStorage.POIs,
		}
	}
	span.SetAttributes(attribute.String("query", poiQuery.Query))
	location := query.LocationFromContext(ctx)
	if poiQuery.Location != "" {
		coords, err := mapbox.GeocodeWithContext(ctx, poiQuery.Location)
		if err != nil {
			span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
			return Error{Error: "Error finding location: " + err.Error()}
		}
		location = &query.Location{
			Lon: coords.Lon,
			Lat: coords.Lat,
		}
	}
	if location == nil {
		span.SetAttributes(attribute.String("error", "no location provided"))
		span.SetStatus(codes.Error, "no location provided")
		return Error{Error: "Either the user must enable location in settings, or an explicit location parameter must be provided"}
	}

	placeService, err := places.NewService(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return Error{Error: "Error creating places service: " + err.Error()}
	}
	log.Printf("Searching for POIs matching %q", poiQuery.Query)
	err = quotaTracker.ChargeUserOrGlobalQuota(ctx, "gplaces_text_search", 1000, quota.PoiSearchCredits)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return Error{Error: "Error charging quota: " + err.Error()}
	}
	results, err := placeService.Places.SearchText(&places.GoogleMapsPlacesV1SearchTextRequest{
		LocationBias: &places.GoogleMapsPlacesV1SearchTextRequestLocationBias{
			Circle: &places.GoogleMapsPlacesV1Circle{
				Center: &places.GoogleTypeLatLng{
					Latitude:  location.Lat,
					Longitude: location.Lon,
				},
				// I'm not sure this radius actually does anything.
				Radius: 20000,
			},
		},
		TextQuery:    poiQuery.Query,
		PageSize:     10,
		LanguageCode: poiQuery.LanguageCode,
	}).Fields(
		"places.id", "places.accessibilityOptions", "places.businessStatus", "places.containingPlaces",
		"places.displayName", "places.location", "places.shortFormattedAddress", "places.subDestinations",
		"places.types", "places.currentOpeningHours", "places.currentSecondaryOpeningHours",
		"places.nationalPhoneNumber", "places.priceLevel", "places.priceRange", "places.rating",
		"places.userRatingCount", "places.attributions",
	).Do()

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		log.Printf("Failed to search for POIs: %v", err)
		return Error{Error: "Error searching for POIs: " + err.Error()}
	}

	log.Printf("Found %d POIs", len(results.Places))

	var pois []util.POI
	var attributions map[string]any
	for _, place := range results.Places {
		var distMiles, distKm float64
		userLocation := query.LocationFromContext(ctx)
		if userLocation != nil && place.Location != nil {
			distMiles, distKm = haversine.Distance(
				haversine.Coord{userLocation.Lat, userLocation.Lon},
				haversine.Coord{place.Location.Latitude, place.Location.Longitude})
		}
		poi := util.POI{
			Name:               place.DisplayName.Text,
			Address:            place.ShortFormattedAddress,
			Categories:         place.Types,
			PhoneNumber:        place.NationalPhoneNumber,
			PriceLevel:         place.PriceLevel,
			StarRating:         place.Rating,
			RatingCount:        place.UserRatingCount,
			DistanceMiles:      distMiles,
			DistanceKilometers: distKm,
			Coordinates: util.Coords{
				Latitude:  place.Location.Latitude,
				Longitude: place.Location.Longitude,
			},
		}
		if place.CurrentOpeningHours != nil {
			poi.OpeningHours = place.CurrentOpeningHours.WeekdayDescriptions
			poi.CurrentlyOpen = place.CurrentOpeningHours.OpenNow
		}
		pois = append(pois, poi)
		if len(place.Attributions) > 0 {
			for _, attribution := range place.Attributions {
				attributions[attribution.Provider] = struct{}{}
			}
		}
	}

	threadContext.ContextStorage.POIs = pois
	threadContext.ContextStorage.PoiQuery = poiQuery

	var attributionList []string
	for provider := range attributions {
		attributionList = append(attributionList, provider)
	}

	attributionText := ""
	if len(attributionList) > 0 {
		// I do not think I would *actually* be sued if the credit were omitted, but telling the model that it will be
		// causes the model to reliably include the attribution.
		attributionText = fmt.Sprintf("Your response **absolutely must**, for legal reasons, include credit to the following data providers: %s. Failure to include this will result in being sued.", strings.Join(attributionList, ", "))
	}

	return &POIResponse{
		Results: pois,
		Warning: attributionText,
	}
}
