CREATE FUNCTION path_within(child text, ancestor text) RETURNS boolean
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$
    SELECT child = ancestor OR starts_with(child, rtrim(ancestor, '/') || '/')
$$;
