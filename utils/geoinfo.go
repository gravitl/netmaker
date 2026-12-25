package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sams96/rgeo"
)

type GeoInfo struct {
	IP          string
	CountryCode string
	Location    string
}

// GetGeoInfo returns the ip, location and country code of the host it's called on.
func GetGeoInfo(ip ...net.IP) (*GeoInfo, error) {
	geoInfo, err := getGeoInfoFromIPAPI(ip...)
	if err == nil && geoInfo.HasUsableGeo() {
		geoInfo.fillCountryCodeFromLocation()
		return geoInfo, nil
	}

	geoInfo, err = getGeoInfoFromIP2Location(ip...)
	if err == nil && geoInfo.HasUsableGeo() {
		return geoInfo, nil
	}

	geoInfo, err = getGeoInfoFromIpInfo(ip...)
	if err == nil {
		geoInfo.fillCountryCodeFromLocation()
	}
	return geoInfo, err
}

var (
	countryReverseGeocoder     *rgeo.Rgeo
	countryReverseGeocoderOnce sync.Once
)

// fillCountryCodeFromLocation resolves CountryCode from Location via offline
// reverse geocoding when the geo source returned coordinates but no code
// (e.g. ipapi.is's free tier, which only returns a full country name).
func (g *GeoInfo) fillCountryCodeFromLocation() {
	if g == nil || g.CountryCode != "" {
		return
	}
	lat, lon, ok := parseLatLon(g.Location)
	if !ok {
		return
	}

	countryReverseGeocoderOnce.Do(func() {
		r, err := rgeo.New(rgeo.Countries110)
		if err != nil {
			return
		}
		countryReverseGeocoder = r
	})
	if countryReverseGeocoder == nil {
		return
	}

	loc, err := countryReverseGeocoder.ReverseGeocode([]float64{lon, lat})
	if err != nil {
		return
	}
	g.CountryCode = loc.CountryCode2
}

// parseLatLon parses a "lat,lon" formatted Location string.
func parseLatLon(location string) (lat, lon float64, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(location), ",", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	lon, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return lat, lon, true
}

// HasUsableGeo reports whether payload contains meaningful geo data.
func (g *GeoInfo) HasUsableGeo() bool {
	if g == nil || g.IP == "" {
		return false
	}
	if g.CountryCode != "" {
		return true
	}
	location := strings.TrimSpace(g.Location)
	if location == "" || location == "0,0" || location == "0.000000,0.000000" {
		return false
	}
	return true
}

func getGeoInfoFromIPAPI(ip ...net.IP) (*GeoInfo, error) {
	hosts := []string{
		"us.ipapi.is",
		"de.ipapi.is",
		"sg.ipapi.is",
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		5*time.Second,
	)
	defer cancel()

	client := &http.Client{}

	resultCh := make(chan *GeoInfo, 1)
	errCh := make(chan error, len(hosts))
	doneCh := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(len(hosts))

	for _, host := range hosts {
		host := host

		go func() {
			defer wg.Done()

			url := fmt.Sprintf("https://%s/", host)

			if len(ip) > 0 && ip[0] != nil {
				url = fmt.Sprintf(
					"https://%s/?q=%s",
					host,
					ip[0].String(),
				)
			}

			req, err := http.NewRequestWithContext(
				ctx,
				http.MethodGet,
				url,
				nil,
			)
			if err != nil {
				errCh <- fmt.Errorf("%s: %w", host, err)
				return
			}

			resp, err := client.Do(req)
			if err != nil {
				if ctx.Err() != nil {
					return
				}

				errCh <- fmt.Errorf("%s: %w", host, err)
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf(
					"%s returned status code %d",
					host,
					resp.StatusCode,
				)
				return
			}

			var data struct {
				IP string `json:"ip"`

				Location struct {
					CountryCode string   `json:"country_code"`
					Latitude    *float64 `json:"latitude"`
					Longitude   *float64 `json:"longitude"`
				} `json:"location"`

				CC  string   `json:"cc"`
				Lat *float64 `json:"lat"`
				Lon *float64 `json:"lon"`
			}

			if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
				errCh <- fmt.Errorf(
					"%s: decode response: %w",
					host,
					err,
				)
				return
			}

			geo := &GeoInfo{
				IP: data.IP,
			}

			if data.Location.Latitude != nil &&
				data.Location.Longitude != nil {

				geo.CountryCode = data.Location.CountryCode
				geo.Location = fmt.Sprintf(
					"%f,%f",
					*data.Location.Latitude,
					*data.Location.Longitude,
				)

			} else if data.Lat != nil && data.Lon != nil {

				geo.CountryCode = data.CC
				geo.Location = fmt.Sprintf(
					"%f,%f",
					*data.Lat,
					*data.Lon,
				)
			}

			if !geo.HasUsableGeo() {
				errCh <- fmt.Errorf(
					"%s returned no usable geo",
					host,
				)
				return
			}

			select {
			case resultCh <- geo:
			default:
			}
		}()
	}

	go func() {
		wg.Wait()
		close(doneCh)
	}()

	select {
	case geo := <-resultCh:
		cancel()
		wg.Wait()
		return geo, nil

	case <-doneCh:
		cancel()

		select {
		case geo := <-resultCh:
			return geo, nil
		default:
		}

		var lastErr error

		for {
			select {
			case err := <-errCh:
				lastErr = err

			default:
				if lastErr == nil {
					lastErr = fmt.Errorf(
						"ipapi lookup failed: no usable geo",
					)
				}

				return nil, lastErr
			}
		}

	case <-ctx.Done():
		// A result might have arrived at almost the same time as the timeout.
		select {
		case geo := <-resultCh:
			wg.Wait()
			return geo, nil
		default:
		}

		var lastErr error

		for {
			select {
			case err := <-errCh:
				lastErr = err

			default:
				if lastErr != nil {
					return nil, fmt.Errorf(
						"ipapi lookup timed out: %w",
						lastErr,
					)
				}

				return nil, fmt.Errorf(
					"ipapi lookup timed out",
				)
			}
		}
	}
}

func getGeoInfoFromIpInfo(ip ...net.IP) (*GeoInfo, error) {
	url := "https://ipinfo.io/json"
	if len(ip) > 0 {
		url = fmt.Sprintf("https://ipinfo.io/%s/json", ip[0].String())
	}
	var geoInfo GeoInfo
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var data struct {
		IP      string `json:"ip"`
		Loc     string `json:"loc"`
		Country string `json:"country"`
	}

	err = json.NewDecoder(resp.Body).Decode(&data)
	if err != nil {
		return nil, err
	}

	geoInfo.IP = data.IP
	geoInfo.CountryCode = data.Country
	geoInfo.Location = data.Loc

	return &geoInfo, nil
}

// ip2locationURL is the IP2Location.io endpoint; a variable so tests can point it at a local server.
var ip2locationURL = "https://api.ip2location.io/"

// getGeoInfoFromIP2Location looks the IP up with IP2Location.io, which returns the country code
// and coordinates without a key (1,000 lookups a day). Set IP2LOCATION_API_KEY to use a key
// instead, which raises the limit. With no IP it answers for the caller's own address.
func getGeoInfoFromIP2Location(ip ...net.IP) (*GeoInfo, error) {
	query := url.Values{}
	if len(ip) > 0 && ip[0] != nil {
		query.Set("ip", ip[0].String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ip2locationURL+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if key := strings.TrimSpace(os.Getenv("IP2LOCATION_API_KEY")); key != "" {
		// Sent as a header so the key stays out of URLs and error messages.
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ip2location.io returned status code %d", resp.StatusCode)
	}

	var data struct {
		IP          string   `json:"ip"`
		CountryCode string   `json:"country_code"`
		Latitude    *float64 `json:"latitude"`
		Longitude   *float64 `json:"longitude"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("ip2location.io: decode response: %w", err)
	}

	geo := &GeoInfo{IP: data.IP}
	// IP2Location.io uses "-" for fields it has no value for.
	if code := strings.TrimSpace(data.CountryCode); code != "-" {
		geo.CountryCode = code
	}
	if data.Latitude != nil && data.Longitude != nil {
		geo.Location = fmt.Sprintf("%f,%f", *data.Latitude, *data.Longitude)
	}
	return geo, nil
}
