-- Incremental: the first build makes the table, and a later one adds only the
-- orders that are not in it. built_in says which of the two a row is from.
{{ config(materialized='incremental', unique_key='id') }}
select
    id,
    amount,
    {% if is_incremental() %}'a later build'{% else %}'the first build'{% endif %} as built_in
from {{ ref('raw_orders') }}
{% if is_incremental() %}
where id > (select max(id) from {{ this }})
{% endif %}
