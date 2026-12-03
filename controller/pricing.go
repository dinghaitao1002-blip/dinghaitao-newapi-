package controller

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		if common.StringsContains(item.EnableGroup, "all") {
			filtered = append(filtered, item)
			continue
		}
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok {
				filtered = append(filtered, item)
				break
			}
		}
	}
	return filtered
}

func GetPricing(c *gin.Context) {
	c.Writer.Header().Add("Vary", "Cookie, Authorization")
	pricing := model.GetPricing()
	userID := c.GetInt("id")
	usableGroup := map[string]string{}
	var group string
	if userID > 0 {
		// Private prices must never enter a browser/proxy shared cache. Identity is
		// supplied only by the verified session/token middleware.
		c.Header("Cache-Control", "private, no-store")
		user, err := model.GetUserCache(userID)
		if err == nil {
			group = user.Group
		}
	}

	usableGroup = service.GetUserUsableGroups(group)
	groupRatio := visibleGroupRatios(group, usableGroup)
	pricing = filterPricingByUsableGroups(pricing, usableGroup)
	pricing = withVisibleGroupModelPricing(pricing, usableGroup)
	if userID > 0 {
		var err error
		pricing, err = withUserModelPricing(pricing, userID)
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}

	c.JSON(200, gin.H{
		"success":            true,
		"data":               pricing,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroup(group),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

func visibleGroupRatios(userGroup string, usableGroups map[string]string) map[string]float64 {
	ratios := make(map[string]float64, len(usableGroups))
	for group := range usableGroups {
		ratio, special := ratio_setting.GetGroupGroupRatio(userGroup, group)
		if !special {
			ratio = ratio_setting.GetGroupRatio(group)
		}
		ratios[group] = ratio
	}
	return ratios
}

// Work on copies: the cached public catalog is shared by viewers with different
// usable groups. Never attach one viewer's group prices to that cache.
func withVisibleGroupModelPricing(pricing []model.Pricing, usableGroups map[string]string) []model.Pricing {
	result := make([]model.Pricing, len(pricing))
	copy(result, pricing)
	for i := range result {
		result[i].GroupModelPricing = nil
		result[i].GroupModelPricingForce = nil
		for group := range usableGroups {
			if !common.StringsContains(result[i].EnableGroup, "all") && !common.StringsContains(result[i].EnableGroup, group) {
				continue
			}
			if rule, ok := helper.GroupModelPricingRuleForModel(group, result[i].ModelName); ok {
				if result[i].GroupModelPricing == nil {
					result[i].GroupModelPricing = make(map[string]billing_setting.GroupModelPricingRule)
				}
				result[i].GroupModelPricing[group] = rule
				if billing_setting.IsGroupModelPricingForced(group) {
					if result[i].GroupModelPricingForce == nil {
						result[i].GroupModelPricingForce = make(map[string]bool)
					}
					result[i].GroupModelPricingForce[group] = true
				}
			}
		}
	}
	return result
}

// The public catalog is shared. Fetch private rows once per viewer and modify
// response-owned slices only; never put a user's prices in the catalog cache.
func withUserModelPricing(pricing []model.Pricing, userID int) ([]model.Pricing, error) {
	prices, err := model.GetUserModelPrices(userID)
	if err != nil {
		return nil, err
	}
	qualityPrices, err := model.GetUserModelImageQualityPrices(userID, "")
	if err != nil {
		return nil, err
	}
	private := make(map[string]float64, len(prices))
	for _, price := range prices {
		if price.Enabled {
			private[price.ModelName] = price.Price
		}
	}
	grids := make(map[string][]model.ImageQualityPriceItem)
	for _, price := range qualityPrices {
		grids[price.ModelName] = append(grids[price.ModelName], model.ImageQualityPriceItem{
			Quality: price.Quality, Resolution: price.Resolution, Price: price.Price, Enabled: price.Enabled,
		})
	}
	result := slices.Clone(pricing)
	for i := range result {
		item := &result[i]
		base := *item
		base.BillingPluginVariants = nil
		name := helper.ResolveBillingModelName(item.ModelName)
		if name != item.ModelName {
			base.BillingMode = billing_setting.GetBillingMode(name)
			base.BillingExpr, _ = billing_setting.GetBillingExpr(name)
			legacyPrice, hasLegacyPrice := ratio_setting.GetModelPrice(name, false)
			base.ModelPrice = legacyPrice
			base.QuotaType = 0
			if hasLegacyPrice {
				base.QuotaType = 1
			}
		}
		_, unit, eligible := model.PrivateModelUnitPrice(base)
		// Task private prices use the client name; ordinary billing uses its
		// canonical billing identity. Do not apply a channel's upstream mapping.
		if _, taskImage := billingexpr.ImageUnitPrice(base.BillingExpr, true); taskImage {
			name = item.ModelName
		} else if unit == "second" {
			name = item.ModelName
		}
		price, hasPrice := private[name]
		applied := false
		_, explicitMode := billing_setting.GetConfiguredBillingMode(name)
		grid, hasGrid := grids[item.ModelName]
		_, taskImage := billingexpr.ImageUnitPrice(base.BillingExpr, true)
		gridApplies := hasGrid && !taskImage && unit != "second" && !(base.BillingMode == billing_setting.BillingModeTieredExpr && explicitMode)
		if gridApplies {
			// A private grid is exclusive, including disabled/missing cells. Never
			// fill them from public prices. Only a complete uniform grid is flat.
			item.ImageQualityPrices = slices.Clone(grid)
			item.ImageQualityPricingEnabled = true
			item.BillingMode = billing_setting.BillingModeImageQuality
			item.BillingExpr = ""
			item.QuotaType = 1
			uniform := len(grid) == 9
			cells := make(map[string]bool, len(grid))
			for _, cell := range grid {
				cells[cell.Quality+"/"+cell.Resolution] = true
				uniform = uniform && cell.Enabled && cell.Price == grid[0].Price
			}
			for _, quality := range []string{model.ImageQualityLow, model.ImageQualityMedium, model.ImageQualityHigh} {
				for _, resolution := range []string{model.ImageResolution1K, model.ImageResolution2K, model.ImageResolution4K} {
					uniform = uniform && cells[quality+"/"+resolution]
				}
			}
			if uniform {
				item.ModelPrice = grid[0].Price
				item.BillingMode = billing_setting.BillingModeTieredExpr
				item.BillingExpr = privateCatalogExpression(grid[0].Price, "image", false)
				item.ImageQualityPricingEnabled, item.ImageQualityPrices = false, nil
				item.BillingUsageSchema, item.BillingUsageExamples = nil, nil
			}
			applied = true
		} else if hasPrice && eligible && (!base.ImageQualityPricingEnabled || (base.BillingMode == billing_setting.BillingModeTieredExpr && explicitMode)) && base.BillingMode != billing_setting.BillingModeImageQuality {
			item.ModelPrice = price
			item.BillingMode, item.BillingExpr, item.QuotaType = base.BillingMode, base.BillingExpr, base.QuotaType
			if unit != "request" {
				_, task := billingexpr.TaskUnitPrice(base.BillingExpr, "image_count")
				item.BillingExpr = privateCatalogExpression(price, unit, task || unit == "second")
			}
			item.ImageQualityPricingEnabled, item.ImageQualityPrices = false, nil
			applied = true
		}
		item.BillingPluginVariants = slices.Clone(item.BillingPluginVariants)
		allVariantsApplied := true
		for j := range item.BillingPluginVariants {
			variant := &item.BillingPluginVariants[j]
			_, variantUnit, allowed := model.PrivateModelUnitPrice(model.Pricing{BillingMode: variant.BillingMode, BillingExpr: variant.BillingExpr})
			variantPrice, configured := private[item.ModelName]
			if variant.BillingMode != billing_setting.BillingModeTieredExpr && applied && unit == "request" && configured {
				// Ratio/per-call providers inherit the response's scalar ModelPrice.
				continue
			}
			if !allowed || !configured {
				allVariantsApplied = false
				continue
			}
			variant.BillingExpr = privateCatalogExpression(variantPrice, variantUnit, true)
		}
		// A group rule normally wins in the UI. Remove it only when the same
		// private override wins for every displayed path. Enforced groups keep
		// their rule and still replace this base price when selected.
		if applied {
			item.GroupModelPricing = maps.Clone(item.GroupModelPricing)
			for group, rule := range item.GroupModelPricing {
				if item.GroupModelPricingForce[group] {
					continue
				}
				if hasGrid && !gridApplies {
					// An explicit ordinary expression normally wins over a grid,
					// but a group-scoped image request checks that grid first.
					// Keep the group view unless its complete grid is uniform
					// with the scalar override used by all provider paths.
					matchingGrid := hasPrice && len(grid) == 9
					for _, cell := range grid {
						matchingGrid = matchingGrid && cell.Enabled && cell.Price == price
					}
					if !matchingGrid {
						continue
					}
				}
				if allVariantsApplied {
					delete(item.GroupModelPricing, group)
				} else if hasPrice && rule.Unit == unit && unit == "image" {
					// Dynamic providers fall back to this group's image unit;
					// their scalar private price wins there too. A common unit
					// can be represented faithfully without flattening their
					// public expression outside this group.
					rule.Expression = privateCatalogExpression(price, unit, false)
					item.GroupModelPricing[group] = rule
				}
			}
		}
	}
	return result, nil
}

func privateCatalogExpression(price float64, unit string, task bool) string {
	amount := strconv.FormatFloat(price, 'g', -1, 64)
	if task {
		key := "image_count"
		if unit == "second" {
			key = "seconds"
		}
		return `tier("user_private", u("` + key + `") * ` + amount + `)`
	}
	return `tier("user_private", fixed(` + amount + `)) * image_count`
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccessT(c, "Model ratios reset", nil)
}

type ModelImageQualityPriceRequest struct {
	ModelName string                        `json:"model_name"`
	Enabled   bool                          `json:"enabled"`
	Prices    []model.ImageQualityPriceItem `json:"prices"`
}

func isImageQualityPublicPriceAllowedModel(modelName string) bool {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return false
	}
	for _, p := range model.GetPricing() {
		if p.ModelName != modelName {
			continue
		}
		for _, endpointType := range p.SupportedEndpointTypes {
			et := strings.ToLower(strings.TrimSpace(string(endpointType)))
			if strings.Contains(et, "image") || strings.Contains(et, "images") {
				return true
			}
		}
		lowerName := strings.ToLower(modelName)
		return strings.Contains(lowerName, "image") ||
			strings.Contains(lowerName, "dall") ||
			strings.Contains(lowerName, "flux") ||
			strings.Contains(lowerName, "mj") ||
			strings.Contains(lowerName, "midjourney")
	}
	return false
}

func GetModelImageQualityPrices(c *gin.Context) {
	modelName := strings.TrimSpace(c.Query("model_name"))
	if modelName == "" {
		common.ApiError(c, fmt.Errorf("model_name is required"))
		return
	}
	prices, err := model.GetModelImageQualityPrices(modelName)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, prices)
}

func SaveModelImageQualityPrices(c *gin.Context) {
	var req ModelImageQualityPriceRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiError(c, err)
		return
	}
	req.ModelName = strings.TrimSpace(req.ModelName)
	if req.ModelName == "" {
		common.ApiError(c, fmt.Errorf("model_name is required"))
		return
	}
	if !isImageQualityPublicPriceAllowedModel(req.ModelName) {
		common.ApiError(c, fmt.Errorf("only image fixed/per-call priced models can use image quality pricing"))
		return
	}
	if err := model.SaveModelImageQualityPrices(req.ModelName, req.Prices, req.Enabled); err != nil {
		common.ApiError(c, err)
		return
	}
	model.InvalidatePricingCache()
	common.ApiSuccess(c, nil)
}

func DeleteModelImageQualityPrices(c *gin.Context) {
	modelName := strings.TrimSpace(c.Query("model_name"))
	if modelName == "" {
		common.ApiError(c, fmt.Errorf("model_name is required"))
		return
	}
	if err := model.DeleteModelImageQualityPrices(modelName); err != nil {
		common.ApiError(c, err)
		return
	}
	model.InvalidatePricingCache()
	common.ApiSuccess(c, nil)
}
